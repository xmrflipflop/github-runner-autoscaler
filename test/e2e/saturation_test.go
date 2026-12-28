//go:build e2e

package e2e

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/xmrflipflop/github-runner-autoscaler/internal/telemetry"
)

// admissionSample records the admission metrics observed during a live
// saturation scenario.
type admissionSample struct {
	mu                                          sync.Mutex
	samples                                     int
	maxPhysical, maxAdvertised, maxUnserved     int
	maxUnservedBeyond, maxProbes, maxCommitted  int
	maxExcess, maxOutstanding, inventoryInvalid int
}

func (a *admissionSample) observe(g telemetry.GlobalSnapshot) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.samples++
	a.maxPhysical = max(a.maxPhysical, g.Physical)
	a.maxAdvertised = max(a.maxAdvertised, g.Advertised)
	a.maxUnserved = max(a.maxUnserved, g.UnservedJobs)
	a.maxUnservedBeyond = max(a.maxUnservedBeyond, g.UnservedJobs-max(g.Available, 0))
	a.maxProbes = max(a.maxProbes, g.ProbeSlots)
	a.maxCommitted = max(a.maxCommitted, g.AdmissionCommitted)
	a.maxExcess = max(a.maxExcess, g.AdmissionExcess)
	a.maxOutstanding = max(a.maxOutstanding, g.OutstandingPolls)
	if !g.InventoryValid {
		a.inventoryInvalid++
	}
}

// TestAdmissionSaturationLive exercises bounded job admission against real
// GitHub under sustained saturation, across two repositories (required in
// release qualification): global limit 2, both scale sets limit 2, the
// default probe budget (1).
//
//  1. Two long jobs of repository A occupy all physical capacity.
//  2. While saturated, two jobs are dispatched to repository B and two more
//     to A; they wait long enough to expose assignment waiting behaviour.
//  3. Every job eventually runs and succeeds.
//
// It records the maximum physical runner count, advertised capacity,
// acquired-but-unserved jobs (in total and beyond free capacity), probe
// slots, admission commitments, assignment cancellations (requeues) and the
// waiting time of every job, and asserts the hard bounds: physical <= 2,
// probes <= 1, and acquired-but-unserved jobs beyond free capacity <= 1.
func TestAdmissionSaturationLive(t *testing.T) {
	const check = "bounded job admission under saturation"
	h := newMultiHarness(t, multiOptions{
		name: "sat", globalMax: 2, globalConc: 2,
		scaleSets: []multiScaleSet{
			{key: "a", maxRunners: 2},
			{key: "b", maxRunners: 2, second: true},
		},
	})
	h.announceCrossRepository()
	a, b := h.scaleSet("a"), h.scaleSet("b")
	h.startController()
	sampler := h.startSampler(2 * time.Second)
	defer sampler.Stop()

	stats := &admissionSample{}
	done := make(chan struct{})
	var sampling sync.WaitGroup
	sampling.Add(1)
	go func() {
		defer sampling.Done()
		for {
			select {
			case <-done:
				return
			case <-time.After(500 * time.Millisecond):
			}
			stats.observe(h.metrics().Global())
		}
	}()

	type run struct {
		ss *harnessScaleSet
		d  dispatched
	}
	// 1. Saturate with two long jobs of A.
	long := []run{{a, h.dispatchTo(a, 180)}, {a, h.dispatchTo(a, 180)}}
	err := h.waitFor(jobActiveTimeout, 2*time.Second, "both long jobs of scale set a to run", func(context.Context) (bool, error) {
		maxBy, _ := sampler.byScaleSet()
		return maxBy["a"] >= 2, nil
	})
	if err != nil {
		notExecuted(t, check, "capacity was never saturated: %v", err)
	}
	// 2. Sustained demand from both repositories while saturated.
	waiting := []run{
		{b, h.dispatchTo(b, 30)}, {b, h.dispatchTo(b, 30)},
		{a, h.dispatchTo(a, 30)}, {a, h.dispatchTo(a, 30)},
	}
	// 3. Every job eventually runs.
	executedIn := map[string]int{}
	waits := map[string][]time.Duration{}
	for _, r := range append(long, waiting...) {
		h.requireRunConclusion(r.d, runCompleteTimeout, conclusionSuccess)
		executedIn[r.ss.url]++
		for _, j := range h.runJobs(r.d) {
			if !j.StartedAt.IsZero() && !j.CreatedAt.IsZero() {
				waits[r.ss.id] = append(waits[r.ss.id], j.StartedAt.Sub(j.CreatedAt))
			}
		}
	}
	close(done)
	sampling.Wait()

	maxCount, samples, _, _, _ := sampler.snapshot()
	maxBy, _ := sampler.byScaleSet()
	stats.mu.Lock()
	defer stats.mu.Unlock()
	for id := range waits {
		sort.Slice(waits[id], func(i, j int) bool { return waits[id][i] < waits[id][j] })
	}
	h.mu.Lock()
	cancelled := h.ctrl.logw.cancelled()
	h.mu.Unlock()
	t.Logf("SATURATION RESULT: daemon samples=%d max containers=%d per scale set %v; metric samples=%d max physical=%d max advertised=%d "+
		"max acquired-but-unserved=%d (beyond free capacity %d) max probes=%d max committed=%d max excess=%d max outstanding poll capacity=%d "+
		"inventory invalid samples=%d cancelled assignments=%d waits a=%v b=%v",
		samples, maxCount, maxBy, stats.samples, stats.maxPhysical, stats.maxAdvertised,
		stats.maxUnserved, stats.maxUnservedBeyond, stats.maxProbes, stats.maxCommitted, stats.maxExcess, stats.maxOutstanding,
		stats.inventoryInvalid, cancelled, waits["a"], waits["b"])
	if samples == 0 || stats.samples == 0 {
		notExecuted(t, check, "no samples recorded")
	}
	if maxCount > 2 || stats.maxPhysical > 2 {
		t.Errorf("global limit 2 exceeded: %d containers, %d physical", maxCount, stats.maxPhysical)
	}
	if stats.maxProbes > 1 {
		t.Errorf("%d probe slots advertised at once, budget 1", stats.maxProbes)
	}
	if stats.maxUnservedBeyond > 1 {
		t.Errorf("%d acquired-but-unserved jobs beyond free capacity, want <= the probe budget 1", stats.maxUnservedBeyond)
	}
	if len(waits["b"]) == 0 {
		t.Error("no job of scale set b ran")
	}
	h.recordCrossRepository(t, "TestAdmissionSaturationLive", executedIn)
}
