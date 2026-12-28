package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/actions/scaleset"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/reconcile"
)

// P1.2 regression tests: globally bounded GitHub job admission.

func offers(n int) []*scaleset.JobAvailable {
	out := make([]*scaleset.JobAvailable, n)
	for i := range out {
		out[i] = &scaleset.JobAvailable{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: int64(100 + i)}}
	}
	return out
}

// TestPollCarriesFreshAdmissionDecision: the capacity a long poll sends is
// the scheduler's latest advertisement, read and recorded as the
// outstanding commitment atomically, not the value the listener loaded.
func TestPollCarriesFreshAdmissionDecision(t *testing.T) {
	c, _ := testController(t)
	var during struct {
		polling bool
		polled  int
	}
	fs := newFakeSession(func(_ context.Context, _, _ int) (*scaleset.RunnerScaleSetMessage, error) {
		during.polling, during.polled, _ = c.pollState()
		return nil, nil
	})
	obs := &observedSession{Client: fs, ctrl: c}
	c.setAdvertised(3)
	if _, err := obs.GetMessage(context.Background(), 0, 99); err != nil {
		t.Fatal(err)
	}
	if got := fs.maxCapacities(); len(got) != 1 || got[0] != 3 {
		t.Fatalf("poll capacity = %v, want the latest advertisement 3 (not the listener's 99)", got)
	}
	if !during.polling || during.polled != 3 {
		t.Fatalf("outstanding poll not recorded while in flight: %+v", during)
	}
	if polling, _, polls := c.pollState(); polling || polls != 1 || c.lastPolled != 3 {
		t.Fatalf("poll not completed: polling=%v polls=%d lastPolled=%d", polling, polls, c.lastPolled)
	}
}

// TestOutstandingPollHoldsCapacityAcrossScaleSets: capacity advertised to a
// poll that is still outstanding is not advertised again to another scale
// set; capacity changes while the poll is outstanding never let the
// commitments exceed free capacity plus the probe budget.
func TestOutstandingPollHoldsCapacityAcrossScaleSets(t *testing.T) {
	m, _ := newTestManager(t, testConfig(2, 2), testScaleSet("repo-a", 2), testScaleSet("repo-b", 2))
	m.cfg.Global.MaxProbeSlots = 1
	a, b := m.pools[0], m.pools[1]
	demand(a, 0)
	demand(b, 0)
	ctx := context.Background()
	a.setAdvertised(2)
	a.beginPoll() // a's poll carries both free slots
	if err := m.schedule(ctx); err != nil {
		t.Fatal(err)
	}
	if got := b.Advertised(); got > 1 {
		t.Fatalf("repo-b advertises %d while repo-a's outstanding poll holds both free slots, want at most the probe", got)
	}
	if g := m.metrics.Global(); g.OutstandingPolls != 2 || g.AdmissionCommitted > 3 {
		t.Fatalf("outstanding=%d committed=%d", g.OutstandingPolls, g.AdmissionCommitted)
	}
	// Session replacement drops the outstanding commitment.
	a.setSession(nil)
	if polling, _, _ := a.pollState(); polling {
		t.Fatal("outstanding poll survived session replacement")
	}
	a.endPoll()
	if err := m.schedule(ctx); err != nil {
		t.Fatal(err)
	}
	if got := a.Advertised() + b.Advertised(); got != 2 {
		t.Fatalf("advertised %d+%d after the poll returned, want the 2 free slots shared", a.Advertised(), b.Advertised())
	}
}

// TestOffersBeyondAllowanceAreDeclined: offered jobs are acquired only
// within the scale set's current admission allowance; normal offers (within
// the advertised capacity, as GitHub counts them) are all acquired.
func TestOffersBeyondAllowanceAreDeclined(t *testing.T) {
	c, _ := testController(t)
	fs := newFakeSession(nil)
	c.setSession(fs)
	c.mu.Lock()
	c.advertised, c.lastPolled = 1, 1
	c.mu.Unlock()
	// Normal: GitHub assigned one job within the advertised capacity 1.
	msg := &scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}, JobAvailableMessages: offers(1)}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if got := fs.acquiredIDs(); len(got) != 1 {
		t.Fatalf("acquired %v, want the admitted offer", got)
	}
	// GitHub exceeded the advertised capacity: assigned 3 > allowance.
	c.mu.Lock()
	c.advertised, c.lastPolled = 1, 1
	c.mu.Unlock()
	msg = &scaleset.RunnerScaleSetMessage{MessageID: 2, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 4}, JobAvailableMessages: offers(3)}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	// allowance 1, assigned 4: all 3 offers lie beyond it.
	if got := fs.acquiredIDs(); len(got) != 1 {
		t.Fatalf("acquired %v, want the 3 offers beyond the allowance declined", got)
	}
}

// TestSupersededSessionNeitherUpdatesDemandNorAcquires: a delayed message
// of a superseded session never updates demand or acquires jobs.
func TestSupersededSessionNeitherUpdatesDemandNorAcquires(t *testing.T) {
	c, fake := testController(t)
	old := c.setSession(newFakeSession(nil))
	current := newFakeSession(nil)
	c.setSession(current)
	msg := &scaleset.RunnerScaleSetMessage{MessageID: 9, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 3}, JobAvailableMessages: offers(2)}
	if err := c.handleMessageGen(context.Background(), old, msg); err != nil {
		t.Fatal(err)
	}
	if c.statistics() != nil || len(current.acquiredIDs()) != 0 || fake.createdCount() != 0 {
		t.Fatalf("superseded message used: stats=%v acquired=%v created=%d", c.statistics(), current.acquiredIDs(), fake.createdCount())
	}
}

// TestAcquisitionFailureReleasesReservation: a failed acquisition ends only
// this session's message handling (the message is redelivered); no runner
// is provisioned for it and its outstanding poll commitment is gone.
func TestAcquisitionFailureReleasesReservation(t *testing.T) {
	c, fake := testController(t)
	fs := newFakeSession(nil)
	fs.acquireErr = errors.New("acquire failed")
	c.setSession(fs)
	c.setAdvertised(3)
	msg := &scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}, JobAvailableMessages: offers(1)}
	if err := c.handleMessage(context.Background(), msg); err == nil {
		t.Fatal("acquisition failure must be reported (the listener redelivers the message)")
	}
	if fake.createdCount() != 0 {
		t.Fatal("provisioned for an offer that was not acquired")
	}
	c.markSessionDown(errors.New("session ended"))
	if polling, _, _ := c.pollState(); polling || c.statistics() != nil {
		t.Fatal("reservation or demand survived the session end")
	}
}

// saturated builds n scale sets sharing max runners, the first `busy` of
// them holding one running runner each, all with waiting demand.
func saturated(t *testing.T, n, maxRunners int) *Manager {
	t.Helper()
	cfg := testConfig(maxRunners, maxRunners)
	cfg.Global.MaxProbeSlots = 1
	scaleSets := make([]config.ScaleSet, 0, n)
	for i := range n {
		scaleSets = append(scaleSets, testScaleSet(fmt.Sprintf("repo-%02d", i), maxRunners))
	}
	m, _ := newTestManager(t, cfg, scaleSets...)
	for i, c := range m.pools {
		if i < maxRunners {
			if err := c.tracker.Recover(fmt.Sprintf("runner-%d", i), fmt.Sprintf("cid-%d", i), reconcile.PhaseRunning, nowMinus(0)); err != nil {
				t.Fatal(err)
			}
			demand(c, 1)
			continue
		}
		c.mu.Lock()
		c.lastStats = &scaleset.RunnerScaleSetStatistic{TotalAvailableJobs: 1}
		c.mu.Unlock()
	}
	return m
}

// TestAdmissionBoundedWithManyScaleSets: ten scale sets sharing four slots
// and fifty sharing two, all capacity held by running jobs, every other
// scale set waiting. The old policy advertised one probe per scale set (6
// and 48 jobs beyond capacity); the budget bounds it to one in total.
func TestAdmissionBoundedWithManyScaleSets(t *testing.T) {
	for _, tc := range []struct{ n, max int }{{10, 4}, {50, 2}} {
		m := saturated(t, tc.n, tc.max)
		for pass := 0; pass < 5; pass++ {
			if err := m.schedule(context.Background()); err != nil {
				t.Fatal(err)
			}
			total := 0
			for _, c := range m.pools {
				total += c.Advertised()
			}
			if total > tc.max+1 {
				t.Fatalf("%d scale sets / %d slots: advertised %d, want <= %d (runners + 1 probe)", tc.n, tc.max, total, tc.max+1)
			}
			if g := m.metrics.Global(); g.ProbeSlots > 1 {
				t.Fatalf("%d probes", g.ProbeSlots)
			}
		}
	}
}

// TestUnhealthyScaleSetHoldsNoProbe: a scale set whose session is down
// neither holds a probe nor admission.
func TestUnhealthyScaleSetHoldsNoProbe(t *testing.T) {
	m := saturated(t, 3, 1)
	down := m.pools[1]
	down.markSessionDown(errors.New("session failed"))
	for pass := 0; pass < 6; pass++ {
		if err := m.schedule(context.Background()); err != nil {
			t.Fatal(err)
		}
		if down.Advertised() != 0 {
			t.Fatalf("pass %d: unhealthy scale set advertises %d", pass, down.Advertised())
		}
	}
	if m.pools[2].Advertised() != 1 {
		t.Fatalf("healthy waiting scale set advertises %d, want the probe", m.pools[2].Advertised())
	}
}
