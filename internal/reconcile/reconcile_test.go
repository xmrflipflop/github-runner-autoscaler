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

	// ScaleUpGap must respect the hard capacity limit: max 4, 3 existing
	// (two of them still provisioning).
	gap := tr.ScaleUpGap(10)
	if gap != 1 {
		t.Fatalf("expected 1 new runner (max 4, 3 existing), got %d", gap)
	}
	for range gap {
		if err := tr.Add(&Runner{Name: tr.NextRunnerName("runner"), Phase: PhaseProvisioning, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if tr.Total() != 4 {
		t.Fatalf("capacity exceeded: %d", tr.Total())
	}
	// At capacity, no further planning.
	if got := tr.ScaleUpGap(10); got != 0 {
		t.Fatalf("expected no more runners at capacity, got %d", got)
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
		if err := tr.SetContainer(name, "cid-"+name, started); err != nil {
			t.Fatal(err)
		}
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

// TestPhysicalCapacity verifies that every record which may hold a
// container counts against MAX_RUNNERS (including unknown and cleaning
// records with a container and ambiguous provisioning records), while
// records confirmed to hold no container do not.
func TestPhysicalCapacity(t *testing.T) {
	tr := NewTracker(CapacityPolicy{MaxRunners: 10}, config.LimitModeAggregate)
	now := time.Now()
	add := func(name string, phase Phase, containerID string) {
		t.Helper()
		if err := tr.Add(&Runner{Name: name, Phase: PhaseProvisioning, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if containerID != "" {
			if err := tr.SetContainer(name, containerID, now); err != nil {
				t.Fatal(err)
			}
		}
		if phase != PhaseProvisioning {
			if err := tr.Move(name, phase); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("provisioning-ambiguous", PhaseProvisioning, "")
	add("idle", PhaseIdle, "cid-idle")
	add("unknown-with-container", PhaseUnknown, "cid-unknown")
	add("unknown-without-container", PhaseUnknown, "")
	add("cleaning-with-container", PhaseCleaning, "cid-cleaning")
	add("cleaning-without-container", PhaseCleaning, "")
	add("failed", PhaseFailed, "")
	if err := tr.Recover("recovered-unknown", "cid-recovered", PhaseIdle, time.Time{}); err != nil {
		t.Fatal(err)
	}

	if tr.Total() != 8 {
		t.Fatalf("Total should count all records, got %d", tr.Total())
	}
	if got := tr.Physical(); got != 5 {
		t.Fatalf("Physical = %d, want 5 (ambiguous provisioning, idle, two unknown and one cleaning with containers)", got)
	}
}

// TestScaleUpGapCountsUnknownContainers is the tracker-level regression for
// the capacity accounting defect: recovered unknown containers must occupy
// capacity, so no additional runners are planned when they already fill
// MAX_RUNNERS.
func TestScaleUpGapCountsUnknownContainers(t *testing.T) {
	tr := NewTracker(CapacityPolicy{MaxRunners: 2}, config.LimitModeAggregate)
	for _, name := range []string{"u1", "u2"} {
		if err := tr.Recover(name, "cid-"+name, PhaseUnknown, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	if got := tr.ScaleUpGap(5); got != 0 {
		t.Fatalf("ScaleUpGap = %d, want 0 with two unknown containers at MAX_RUNNERS=2", got)
	}
}

// TestGetReturnsSnapshot verifies callers cannot mutate tracked state
// through values returned by Get or All.
func TestGetReturnsSnapshot(t *testing.T) {
	tr := NewTracker(CapacityPolicy{MaxRunners: 2}, config.LimitModeAggregate)
	in := &Runner{Name: "r", Phase: PhaseProvisioning, CreatedAt: time.Now()}
	if err := tr.Add(in); err != nil {
		t.Fatal(err)
	}
	in.Phase = PhaseRunning // mutating the argument after Add must not leak in

	r, _ := tr.Get("r")
	r.Phase = PhaseRunning
	r.JobID = "mutated"
	for _, snap := range tr.All() {
		snap.ContainerID = "mutated"
	}

	got, _ := tr.Get("r")
	if got.Phase != PhaseProvisioning || got.JobID != "" || got.ContainerID != "" {
		t.Fatalf("tracked state mutated through a snapshot: %+v", got)
	}
}

// TestMarkRunningIsAtomic verifies the phase change and job assignment
// happen together and respect the lifecycle graph. A job event is
// authoritative registration evidence, so an unconfirmed provisioning runner
// is resolved through unknown into running; a runner already confirmed
// registered follows the plain provisioning->idle->running path.
func TestMarkRunningIsAtomic(t *testing.T) {
	tr := NewTracker(CapacityPolicy{MaxRunners: 2}, config.LimitModeAggregate)
	_ = tr.Add(&Runner{Name: "r", Phase: PhaseProvisioning, CreatedAt: time.Now()})
	if err := tr.MarkRunning("r", "job"); err != nil {
		t.Fatal(err)
	}
	got, _ := tr.Get("r")
	if got.Phase != PhaseRunning || got.JobID != "job" {
		t.Fatalf("MarkRunning result wrong: %+v", got)
	}
	if !got.Registered {
		t.Fatal("a job event must mark the runner registered")
	}

	// A redelivered (or delayed) job started event for a running runner is
	// idempotent and never replaces the recorded job.
	if err := tr.MarkRunning("r", "other"); err != nil {
		t.Fatalf("running->running must be idempotent: %v", err)
	}
	if got, _ := tr.Get("r"); got.JobID != "job" {
		t.Fatalf("a repeated event must not replace the job, got %q", got.JobID)
	}

	// A runner marked running from GitHub's busy status (job ID unknown)
	// records the job ID from the delayed job started event.
	_ = tr.Add(&Runner{Name: "b", Phase: PhaseProvisioning, CreatedAt: time.Now()})
	if err := tr.MarkRunning("b", ""); err != nil {
		t.Fatal(err)
	}
	if err := tr.MarkRunning("b", "late-job"); err != nil {
		t.Fatal(err)
	}
	if got, _ := tr.Get("b"); got.JobID != "late-job" {
		t.Fatalf("delayed job started must record the job ID, got %q", got.JobID)
	}

	// A rejected transition must not record the job: cleaning->running is
	// not a valid transition.
	_ = tr.Add(&Runner{Name: "c", Phase: PhaseProvisioning, CreatedAt: time.Now()})
	_ = tr.Move("c", PhaseCleaning)
	if err := tr.MarkRunning("c", "x"); err == nil {
		t.Fatal("cleaning->running must be rejected")
	}
	if got, _ := tr.Get("c"); got.JobID != "" {
		t.Fatalf("rejected transition must not record the job, got %q", got.JobID)
	}
}

// TestLookupFailureResetsNotReadyWindow verifies that the not-ready window
// is continuous: a failed lookup restarts it, so an API outage is never
// counted as time the runner was observed offline.
func TestLookupFailureResetsNotReadyWindow(t *testing.T) {
	tr := NewTracker(CapacityPolicy{MaxRunners: 2}, config.LimitModeAggregate)
	_ = tr.Add(&Runner{Name: "r", Phase: PhaseProvisioning, CreatedAt: time.Now()})
	_ = tr.SetContainer("r", "cid", time.Now())
	t0 := time.Now().Add(-time.Hour)
	tr.RecordLookup("r", true, false, t0)
	if got := tr.NotReadyExpired(time.Minute, time.Now()); len(got) != 1 {
		t.Fatalf("expired = %v, want [r] after a continuous offline window", got)
	}
	tr.RecordLookup("r", false, true, time.Now())
	if got, _ := tr.Get("r"); !got.NotReadySince.IsZero() || !got.LookupFailing {
		t.Fatalf("failed lookup must reset the window and mark failing: %+v", got)
	}
	now := time.Now()
	tr.RecordLookup("r", true, false, now)
	if got := tr.NotReadyExpired(time.Minute, now.Add(30*time.Second)); len(got) != 0 {
		t.Fatalf("expired = %v: the window must restart after a failed lookup", got)
	}
	if got := tr.NotReadyExpired(time.Minute, now.Add(2*time.Minute)); len(got) != 1 {
		t.Fatalf("expired = %v, want [r] once the new window exceeds the timeout", got)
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
		_ = tr.SetContainer(name, "cid-"+name, started)
		if phase != PhaseProvisioning {
			_ = tr.Move(name, phase)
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
