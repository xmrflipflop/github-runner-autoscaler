package reconcile

import (
	"testing"
	"time"

	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
)

func TestCapacityPolicyDesired(t *testing.T) {
	policy := CapacityPolicy{MaxRunners: 5, MinIdleRunners: 1}

	cases := []struct {
		name         string
		assignedJobs int
		inFlight     int
		want         int
	}{
		{"idle scale to zero", 0, 0, 1},
		{"single job", 1, 0, 2},
		{"capped at max", 100, 0, 5},
		{"in-flight counts toward capacity", 2, 2, 1},
		{"in-flight exceeds demand", 0, 3, 0},
		{"negative jobs clamped", -5, 0, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := policy.Desired(tc.assignedJobs, tc.inFlight)
			if got != tc.want {
				t.Fatalf("Desired(%d, %d) = %d, want %d", tc.assignedJobs, tc.inFlight, got, tc.want)
			}
		})
	}
}

func TestLifecycleTransitions(t *testing.T) {
	valid := []struct{ from, to Phase }{
		{PhaseProvisioning, PhaseIdle},
		{PhaseProvisioning, PhaseFailed},
		{PhaseProvisioning, PhaseCleaning},
		{PhaseProvisioning, PhaseUnknown},
		{PhaseIdle, PhaseRunning},
		{PhaseIdle, PhaseCleaning},
		{PhaseIdle, PhaseUnknown},
		{PhaseRunning, PhaseCleaning},
		{PhaseRunning, PhaseFailed},
		{PhaseRunning, PhaseUnknown},
		{PhaseCleaning, PhaseFailed},
		{PhaseCleaning, PhaseCleaning}, // idempotent cleanup retry
		{PhaseFailed, PhaseCleaning},
		{PhaseUnknown, PhaseIdle},
		{PhaseUnknown, PhaseRunning},
		{PhaseUnknown, PhaseCleaning},
		{PhaseUnknown, PhaseFailed},
	}
	for _, tc := range valid {
		if err := Transition(tc.from, tc.to); err != nil {
			t.Errorf("expected valid transition %s->%s: %v", tc.from, tc.to, err)
		}
	}

	invalid := []struct{ from, to Phase }{
		{PhaseRunning, PhaseIdle}, // a runner never runs two jobs
		{PhaseIdle, PhaseProvisioning},
		{PhaseCleaning, PhaseIdle},
		{PhaseFailed, PhaseIdle},
		{PhaseFailed, PhaseRunning},
		{PhaseUnknown, PhaseProvisioning},
	}
	for _, tc := range invalid {
		if err := Transition(tc.from, tc.to); err == nil {
			t.Errorf("expected invalid transition %s->%s", tc.from, tc.to)
		}
	}
}

const testRunner = "runner-1"

func TestTrackerDuplicateAdd(t *testing.T) {
	tr := NewTracker(CapacityPolicy{MaxRunners: 3}, config.LimitModeAggregate)
	r := &Runner{Name: testRunner, Phase: PhaseProvisioning}
	if err := tr.Add(r); err != nil {
		t.Fatal(err)
	}
	if err := tr.Add(&Runner{Name: testRunner, Phase: PhaseProvisioning}); err == nil {
		t.Fatal("duplicate runner add should fail")
	}
}

func TestTrackerMoveValidatesPhases(t *testing.T) {
	tr := NewTracker(CapacityPolicy{MaxRunners: 3}, config.LimitModeAggregate)
	_ = tr.Add(&Runner{Name: "runner-1", Phase: PhaseProvisioning})

	if err := tr.Move(testRunner, PhaseRunning); err == nil {
		t.Fatal("provisioning->running should be invalid")
	}
	if err := tr.Move(testRunner, PhaseIdle); err != nil {
		t.Fatal(err)
	}
	if err := tr.Move(testRunner, PhaseRunning); err != nil {
		t.Fatal(err)
	}
	if err := tr.Move(testRunner, PhaseIdle); err == nil {
		t.Fatal("running->idle should be invalid (one job per runner)")
	}
	if err := tr.Move("missing", PhaseIdle); err == nil {
		t.Fatal("moving unknown runner should fail")
	}
}

func TestTrackerCountsAndConcurrency(t *testing.T) {
	tr := NewTracker(CapacityPolicy{MaxRunners: 4, MinIdleRunners: 0}, config.LimitModeAggregate)
	_ = tr.Add(&Runner{Name: "a", Phase: PhaseProvisioning, CreatedAt: time.Now()})
	_ = tr.Add(&Runner{Name: "b", Phase: PhaseProvisioning, CreatedAt: time.Now()})
	if err := tr.Add(&Runner{Name: "c", Phase: PhaseProvisioning, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := tr.Move("c", PhaseIdle); err != nil {
		t.Fatal(err)
	}

	if tr.Total() != 3 || tr.InFlight() != 2 || tr.IdleCount() != 1 || tr.BusyCount() != 0 {
		t.Fatalf("counts wrong: total=%d inflight=%d idle=%d busy=%d", tr.Total(), tr.InFlight(), tr.IdleCount(), tr.BusyCount())
	}

	// PlanScaleUp must respect the hard capacity limit: max 4, 3 existing.
	names := tr.PlanScaleUp(10, time.Now())
	if len(names) != 1 {
		t.Fatalf("expected 1 new runner (max 4, 3 existing), got %d", len(names))
	}
	for _, n := range names {
		if err := tr.Add(&Runner{Name: n, Phase: PhaseProvisioning, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if tr.Total() != 4 {
		t.Fatalf("capacity exceeded: %d", tr.Total())
	}
	// At capacity, no further planning.
	if got := tr.PlanScaleUp(10, time.Now()); len(got) != 0 {
		t.Fatalf("expected no more runners at capacity, got %d", len(got))
	}
}

func TestExpiry(t *testing.T) {
	now := time.Now()
	tr := NewTracker(CapacityPolicy{MaxRunners: 10}, config.LimitModeAggregate)
	addIdle := func(name string, started time.Time) {
		t.Helper()
		if err := tr.Add(&Runner{Name: name, Phase: PhaseProvisioning, CreatedAt: started.Add(-time.Minute)}); err != nil {
			t.Fatal(err)
		}
		if err := tr.Move(name, PhaseIdle); err != nil {
			t.Fatal(err)
		}
		r, _ := tr.Get(name)
		r.StartedAt = started
	}
	addIdle("stale-idle", now.Add(-20*time.Minute))
	addIdle("fresh-idle", now)
	if err := tr.Add(&Runner{Name: "old", Phase: PhaseProvisioning, CreatedAt: now.Add(-8 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := tr.Move("old", PhaseIdle); err != nil {
		t.Fatal(err)
	}
	if err := tr.Move("old", PhaseRunning); err != nil {
		t.Fatal(err)
	}
	r, _ := tr.Get("old")
	r.CreatedAt = now.Add(-8 * time.Hour)

	idle := tr.ExpireIdle(10*time.Minute, now)
	if len(idle) != 1 || idle[0] != "stale-idle" {
		t.Fatalf("idle expiry wrong: %v", idle)
	}
	lifetime := tr.ExpireLifetime(6*time.Hour, now)
	if len(lifetime) != 1 || lifetime[0] != "old" {
		t.Fatalf("lifetime expiry wrong: %v", lifetime)
	}
}

func TestRecoverIdempotent(t *testing.T) {
	tr := NewTracker(CapacityPolicy{MaxRunners: 5}, config.LimitModeAggregate)
	started := time.Now()
	if err := tr.Recover("runner-1", "cid123", PhaseRunning, started); err != nil {
		t.Fatal(err)
	}
	// Duplicate recovery (redelivered message or restart) is a no-op.
	if err := tr.Recover("runner-1", "cid123", PhaseRunning, started); err != nil {
		t.Fatalf("duplicate recover should be idempotent: %v", err)
	}
	// Conflicting container for same name is an error.
	if err := tr.Recover("runner-1", "cid999", PhaseRunning, started); err == nil {
		t.Fatal("conflicting recovery should fail")
	}
	r, ok := tr.Get("runner-1")
	if !ok || r.ContainerID != "cid123" {
		t.Fatalf("recovered runner wrong: %+v", r)
	}
}

func TestRegistrationTimeoutExceeded(t *testing.T) {
	now := time.Now()
	tr := NewTracker(CapacityPolicy{MaxRunners: 5}, config.LimitModeAggregate)
	_ = tr.Add(&Runner{Name: "stuck", Phase: PhaseProvisioning, CreatedAt: now.Add(-10 * time.Minute)})
	_ = tr.Add(&Runner{Name: "fresh", Phase: PhaseProvisioning, CreatedAt: now})

	got := tr.RegistrationTimeoutExceeded(5*time.Minute, now)
	if len(got) != 1 || got[0] != "stuck" {
		t.Fatalf("registration timeout wrong: %v", got)
	}
}

func TestNextRunnerNameUnique(t *testing.T) {
	tr := NewTracker(CapacityPolicy{MaxRunners: 5}, config.LimitModeAggregate)
	seen := map[string]bool{}
	for range 100 {
		name := tr.NextRunnerName("runner")
		if seen[name] {
			t.Fatalf("duplicate runner name %q", name)
		}
		seen[name] = true
	}
	// Names must survive a tracker reset: two independent trackers (simulating
	// controller restarts) must not produce colliding names.
	tr2 := NewTracker(CapacityPolicy{MaxRunners: 5}, config.LimitModeAggregate)
	for range 50 {
		name := tr2.NextRunnerName("runner")
		if seen[name] {
			t.Fatalf("runner name %q collides across tracker instances", name)
		}
	}
}

// TestActiveExcludesFailedAndUnknown verifies that failed and unknown
// records do not consume capacity, so a provisioning failure cannot
// permanently block the scale set.
func TestActiveExcludesFailedAndUnknown(t *testing.T) {
	tr := NewTracker(CapacityPolicy{MaxRunners: 3}, config.LimitModeAggregate)
	_ = tr.Add(&Runner{Name: "a", Phase: PhaseProvisioning, CreatedAt: time.Now()})
	_ = tr.Move("a", PhaseIdle)
	_ = tr.Add(&Runner{Name: "b", Phase: PhaseProvisioning, CreatedAt: time.Now()})
	_ = tr.Move("b", PhaseFailed)
	_ = tr.Add(&Runner{Name: "c", Phase: PhaseProvisioning, CreatedAt: time.Now()})
	_ = tr.Move("c", PhaseUnknown)

	if tr.Total() != 3 {
		t.Fatalf("Total should count all records, got %d", tr.Total())
	}
	if tr.Active() != 1 {
		t.Fatalf("Active should exclude failed and unknown, got %d", tr.Active())
	}
}

// TestSurplusIdle verifies active scale-down selects only idle runners and
// never running ones, oldest idle first.
func TestSurplusIdle(t *testing.T) {
	now := time.Now()
	tr := NewTracker(CapacityPolicy{MaxRunners: 5}, config.LimitModeAggregate)
	add := func(name string, phase Phase, started time.Time) {
		t.Helper()
		_ = tr.Add(&Runner{Name: name, Phase: PhaseProvisioning, CreatedAt: started.Add(-time.Hour)})
		if phase != PhaseProvisioning {
			_ = tr.Move(name, phase)
			r, _ := tr.Get(name)
			r.StartedAt = started
		}
	}
	add("run-1", PhaseRunning, now.Add(-3*time.Minute))
	add("idle-old", PhaseIdle, now.Add(-10*time.Minute))
	add("idle-new", PhaseIdle, now.Add(-1*time.Minute))

	// Desired 2 with 3 active: retire the oldest idle runner only.
	got := tr.SurplusIdle(2)
	if len(got) != 1 || got[0] != "idle-old" {
		t.Fatalf("expected oldest idle retired, got %v", got)
	}
	// Desired >= active: nothing retired.
	if got := tr.SurplusIdle(3); len(got) != 0 {
		t.Fatalf("expected no retirement at capacity, got %v", got)
	}
	// Desired 0 with a running runner: running is never retired.
	if got := tr.SurplusIdle(0); len(got) != 2 {
		t.Fatalf("expected both idle retired, running preserved, got %v", got)
	}
}

// TestExpireFailed verifies failed records are garbage-collected after the
// retention window.
func TestExpireFailed(t *testing.T) {
	now := time.Now()
	tr := NewTracker(CapacityPolicy{MaxRunners: 5}, config.LimitModeAggregate)
	_ = tr.Add(&Runner{Name: "old-fail", Phase: PhaseProvisioning, CreatedAt: now.Add(-1 * time.Hour)})
	_ = tr.Move("old-fail", PhaseFailed)
	_ = tr.Add(&Runner{Name: "new-fail", Phase: PhaseProvisioning, CreatedAt: now})
	_ = tr.Move("new-fail", PhaseFailed)

	got := tr.ExpireFailed(10*time.Minute, now)
	if len(got) != 1 || got[0] != "old-fail" {
		t.Fatalf("expected only old failed record expired, got %v", got)
	}
}

// TestRecoverZeroStartedAtIsUnknown verifies that recovering a container
// whose start time cannot be determined yields the unknown phase.
func TestRecoverZeroStartedAtIsUnknown(t *testing.T) {
	tr := NewTracker(CapacityPolicy{MaxRunners: 5}, config.LimitModeAggregate)
	if err := tr.Recover("r1", "cid1", PhaseIdle, time.Time{}); err != nil {
		t.Fatal(err)
	}
	r, ok := tr.Get("r1")
	if !ok {
		t.Fatal("runner not tracked")
	}
	if r.Phase != PhaseUnknown {
		t.Fatalf("phase = %s, want unknown for zero start time", r.Phase)
	}
}
