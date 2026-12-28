package controller

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/actions/scaleset"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
)

// TestAdmissionPassIsAtomicWithPollCreation: P1 regression for the race
// between a global admission pass and concurrent long-poll creation.
//
// The last scale set advertises the only free slot from an earlier pass and
// is between two long polls; the others now wait for jobs, so the next pass
// moves the free slot (and, in bounded-probe mode, the probe) to them. The
// pass is paused right after its admission snapshot, the stale scale set's
// listener issues a poll, then the pass resumes. Before the admission
// coordinator, the poll started with the PREVIOUS advertisement (1) while
// the pass advertised the same slot to another scale set: one slot was
// committed twice (strict mode: 2 jobs admitted for 1 slot; bounded mode:
// 3 for 1 slot + 1 probe). Now the poll waits for the pass and carries its
// new advertisement, and the commitments stay within free capacity plus
// the probe budget.
func TestAdmissionPassIsAtomicWithPollCreation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		probes int
		sets   int
	}{
		{"strict zero-probe", 0, 2},
		{"bounded probe", 1, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(1, 1)
			cfg.Global.MaxProbeSlots = tc.probes
			sets := make([]config.ScaleSet, 0, tc.sets)
			for i := range tc.sets {
				sets = append(sets, testScaleSet(fmt.Sprintf("repo-%c", 'a'+i), 1))
			}
			m, _ := newTestManager(t, cfg, sets...)
			stale := m.pools[len(m.pools)-1]
			for _, c := range m.pools[:len(m.pools)-1] {
				c.mu.Lock()
				c.lastStats = &scaleset.RunnerScaleSetStatistic{TotalAvailableJobs: 1}
				c.mu.Unlock()
			}
			demand(stale, 0)
			stale.setAdvertised(1) // the free slot, advertised by the previous pass

			snapshot, resume := make(chan struct{}), make(chan struct{})
			m.admission.planned = func() {
				close(snapshot)
				<-resume
			}
			contended := make(chan struct{})
			var once sync.Once
			m.admission.contended = func() { once.Do(func() { close(contended) }) }

			polled := make(chan int, 1)
			release := make(chan struct{})
			fs := newFakeSession(func(_ context.Context, _, capacity int) (*scaleset.RunnerScaleSetMessage, error) {
				polled <- capacity
				<-release
				return nil, nil
			})
			obs := &observedSession{Client: fs, ctrl: stale}
			ctx := context.Background()

			passDone := make(chan error, 1)
			go func() { passDone <- m.schedule(ctx) }()
			<-snapshot

			pollDone := make(chan error, 1)
			go func() {
				_, err := obs.GetMessage(ctx, 0, 99)
				pollDone <- err
			}()
			capacity := -1
			select {
			case <-contended: // the poll waits for the pass in progress
			case capacity = <-polled: // the poll started inside the pass
			}
			close(resume)
			if err := <-passDone; err != nil {
				t.Fatal(err)
			}
			if capacity < 0 {
				capacity = <-polled
			}

			if got := stale.Advertised(); capacity != got {
				t.Errorf("the poll carried %d, but the pass advertises %d to that scale set", capacity, got)
			}
			// No runner exists: every advertised or polled slot is admission
			// beyond base and must fit free capacity (1) plus the probes.
			committed := 0
			for _, c := range m.pools {
				polling, polledCap, _ := c.pollState()
				commit := c.Advertised()
				if polling {
					commit = max(commit, polledCap)
				}
				committed += commit
			}
			if budget := cfg.Global.MaxRunners + tc.probes; committed > budget {
				t.Errorf("%d jobs admitted for %d free slot(s) and %d probe(s): capacity committed twice", committed, cfg.Global.MaxRunners, tc.probes)
			}
			if g := m.metrics.Global(); g.ProbeSlots > tc.probes {
				t.Errorf("%d probes advertised, budget %d", g.ProbeSlots, tc.probes)
			}

			close(release)
			if err := <-pollDone; err != nil {
				t.Fatal(err)
			}
		})
	}
}
