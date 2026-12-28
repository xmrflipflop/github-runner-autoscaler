package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/docker"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/reconcile"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/state"
)

// P1.1 regression tests: global physical capacity accounting stays
// conservative during ambiguous Docker failures.

// totalPhysical is the global physical count the scheduler uses.
func totalPhysical(m *Manager) int {
	n := m.unattributed - sumMap(m.untracked)
	for _, c := range m.pools {
		n += c.tracker.Physical() + m.untracked[c.ss.ID]
	}
	return n
}

// liveContainers counts containers that exist across all fakes.
func liveContainers(fakes []*fakeProvisioner) int {
	n := 0
	for _, f := range fakes {
		f.mu.Lock()
		n += len(f.containers)
		f.mu.Unlock()
	}
	return n
}

// TestDelayedCreationAfterTimeoutNeverOverProvisions: a container creation
// times out without an answer, the controller retries capacity from the
// last statistics, and the daemon creates the container later. The
// reservation must be held across the delay so the delayed container and
// a replacement never exceed the global limit. (Fails against 3230083: the
// first reconciliation released the reservation and provisioned a
// replacement, so two containers existed under global.max_runners 1.)
func TestDelayedCreationAfterTimeoutNeverOverProvisions(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(1, 1), testScaleSet("repo-a", 2), testScaleSet("repo-b", 2))
	for _, f := range fakes {
		f.live = true
	}
	ctx := context.Background()
	a := m.pools[0]
	var delayed string
	fakes[0].createHook = func(name string) (string, error, bool) {
		if delayed == "" {
			delayed = name
			return "", fmt.Errorf("create %s: %w", name, context.DeadlineExceeded), true
		}
		return "", nil, false
	}
	demand(a, 2)
	demand(m.pools[1], 2)
	if err := m.schedule(ctx); err != nil {
		t.Fatal(err)
	}
	if delayed == "" || totalPhysical(m) != 1 {
		t.Fatalf("ambiguous creation must hold the only slot: physical=%d", totalPhysical(m))
	}
	// Several reconciliation passes run before the daemon finishes.
	for range 3 {
		a.mu.Lock()
		a.provisionFailures = 0 // no backoff: retry at every pass
		a.mu.Unlock()
		m.tick(ctx)
		if live := liveContainers(fakes); live+(totalPhysical(m)-live) > 1 || fakes[0].createdCount()+fakes[1].createdCount() != 0 {
			t.Fatalf("replacement provisioned while the ambiguous creation may still complete: created=%d/%d physical=%d",
				fakes[0].createdCount(), fakes[1].createdCount(), totalPhysical(m))
		}
	}
	// The delayed container appears.
	fakes[0].addContainer("cid-"+delayed, delayed, stateRunning)
	m.tick(ctx)
	if live := liveContainers(fakes); live > 1 {
		t.Fatalf("%d containers exist under global.max_runners 1", live)
	}
	r, ok := a.tracker.Get(delayed)
	if !ok || r.ContainerID != "cid-"+delayed {
		t.Fatalf("delayed container not re-attached to its reservation: %+v (tracked=%v)", r, ok)
	}
	if totalPhysical(m) != 1 || m.unattributed != 0 {
		t.Fatalf("physical=%d unattributed=%d, want the delayed container counted exactly once", totalPhysical(m), m.unattributed)
	}
}

// TestLateContainerAfterReservationExpiry documents the residual risk of
// the bounded ambiguous-creation hold. The reservation is released after
// ambiguousCreateHold and minAbsentObservations complete inventories
// without the container, and another scale set reuses the slot; then the
// daemon completes the creation. A finite window cannot prove absence, so
// the global limit (1) is exceeded temporarily. What is guaranteed: the
// late container is adopted into its own record and counted exactly once,
// the event is reported, nothing new is provisioned or admitted beyond
// existing runners while over capacity, and the container (whose identity
// was deregistered at release, so it never becomes ready) is removed after
// the registration timeout, restoring the limit.
func TestLateContainerAfterReservationExpiry(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(1, 1), testScaleSet("repo-a", 2), testScaleSet("repo-b", 2))
	for _, f := range fakes {
		f.live = true
	}
	ctx := context.Background()
	a, b := m.pools[0], m.pools[1]
	regA := &fakeRegistry{def: onlineIdle}
	a.SetRunnerRegistry(regA)
	var delayed string
	fakes[0].createHook = func(name string) (string, error, bool) {
		if delayed == "" {
			delayed = name
			return "", fmt.Errorf("create %s: %w", name, context.DeadlineExceeded), true
		}
		return "", nil, false
	}
	demand(a, 1)
	demand(b, 0)
	if err := m.schedule(ctx); err != nil {
		t.Fatal(err)
	}
	if delayed == "" || totalPhysical(m) != 1 {
		t.Fatalf("ambiguous creation must hold the only slot: physical=%d", totalPhysical(m))
	}

	// The reservation expires: the hold window passed and complete
	// inventories keep missing the container. Repository B's job takes the
	// released slot.
	demand(a, 0)
	demand(b, 1)
	a.tracker.AgeAmbiguous(delayed, ambiguousCreateHold)
	for range minAbsentObservations {
		m.tick(ctx)
	}
	if r, ok := a.tracker.Get(delayed); !ok || r.Phase != reconcile.PhaseFailed {
		t.Fatalf("reservation not released after the hold: %+v (tracked=%v)", r, ok)
	}
	if got := regA.deregs(); len(got) != 1 || got[0] != delayed {
		t.Fatalf("identity of the released creation not deregistered: %v", got)
	}
	if fakes[1].createdCount() != 1 || liveContainers(fakes) != 1 {
		t.Fatalf("released slot not reused: created b=%d live=%d", fakes[1].createdCount(), liveContainers(fakes))
	}

	// The daemon completes the creation after the expiry. Its identity is
	// gone, so the runner never registers.
	regA.set(delayed, absent)
	fakes[0].addContainer("cid-"+delayed, delayed, stateRunning)
	demand(a, 2)
	demand(b, 2)
	m.tick(ctx)
	if live := liveContainers(fakes); live != 2 {
		t.Fatalf("%d containers, want the late container next to b's runner (the documented temporary over-capacity)", live)
	}
	r, ok := a.tracker.Get(delayed)
	if !ok || r.ContainerID != "cid-"+delayed || r.Phase != reconcile.PhaseUnknown {
		t.Fatalf("late container not adopted into its own record: %+v (tracked=%v)", r, ok)
	}
	if totalPhysical(m) != 2 || m.unattributed != 0 {
		t.Fatalf("physical=%d unattributed=%d, want the late container counted exactly once", totalPhysical(m), m.unattributed)
	}
	if got := a.metrics.LateCreations(); got != 1 {
		t.Fatalf("late creations = %d, want 1", got)
	}
	g := m.metrics.Global()
	if g.OverCapacity != 1 || g.ProbeSlots != 0 {
		t.Fatalf("over capacity %d probes %d, want the excess reported and no probe", g.OverCapacity, g.ProbeSlots)
	}
	if created := fakes[0].createdCount() + fakes[1].createdCount(); created != 1 {
		t.Fatalf("%d creations while over capacity, want none beyond b's runner", created)
	}
	// No free share and no probe: each scale set advertises at most its
	// runners and the jobs GitHub already assigned to it (2 each).
	for _, c := range []*Controller{a, b} {
		if adv, phys := c.Advertised(), c.tracker.Physical(); adv > max(phys, 2) {
			t.Fatalf("%s advertises %d beyond its %d runners and 2 assigned jobs while over capacity", c.ss.ID, adv, phys)
		}
	}

	// The late runner never becomes ready: the next tick observes it absent
	// (starting its not-ready window), and it is retired after the
	// registration timeout (fresh lookup), restoring the limit.
	m.tick(ctx)
	if r, _ := a.tracker.Get(delayed); r.NotReadySince.IsZero() {
		t.Fatalf("late runner not observed as not ready: %+v", r)
	}
	a.tracker.AgeNotReady(delayed, a.ss.RegistrationTimeout+time.Minute)
	m.tick(ctx)
	if _, ok := a.tracker.Get(delayed); ok {
		t.Fatal("late container still tracked after the registration timeout")
	}
	if live := liveContainers(fakes); live != 1 || totalPhysical(m) != 1 {
		t.Fatalf("live=%d physical=%d after the late container was retired, want 1", live, totalPhysical(m))
	}
}

// TestContainerAppearingBetweenReconciliationAndAccountingIsCounted: the
// scale set's own listing misses a container that the daemon-wide listing
// sees. (Fails against 3230083: per-scale-set reconciliation listed
// separately, the global listing ignored owned containers missing from the
// tracker, so the container was counted nowhere and a replacement was
// provisioned.) The pass now uses ONE inventory for reconciliation and
// accounting.
func TestContainerAppearingBetweenReconciliationAndAccountingIsCounted(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(1, 1), testScaleSet("repo-a", 1), testScaleSet("repo-b", 1))
	ctx := context.Background()
	// Visible to the daemon-wide listing only (it "appeared" after the
	// scale set's own listing).
	m.daemon.(*fakeDaemon).extra = []container.Summary{{ID: "cid-late", State: stateRunning, Labels: labelsFor("repo-a", "runner-late")}}
	demand(m.pools[0], 0)
	demand(m.pools[1], 1)
	m.tick(ctx)
	if got := fakes[1].createdCount(); got != 0 {
		t.Fatalf("repo-b provisioned %d runner(s) while repo-a's late container holds the only global slot", got)
	}
	if totalPhysical(m) != 1 {
		t.Fatalf("physical = %d, want the late container counted", totalPhysical(m))
	}
}

// TestOwnedContainerWithoutTrackerRecordIsCounted: an owned container its
// tracker cannot adopt (its runner name is tracked with another container)
// still holds global and per-scale-set capacity, and a tracked runner is
// never counted twice.
func TestOwnedContainerWithoutTrackerRecordIsCounted(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(2, 2), testScaleSet("repo-a", 2), testScaleSet("repo-b", 2))
	ctx := context.Background()
	a := m.pools[0]
	if err := a.tracker.Recover(runnerX, "cid-x1", reconcile.PhaseRunning, nowMinus(0)); err != nil {
		t.Fatal(err)
	}
	fakes[0].listResult = []container.Summary{
		{ID: "cid-x1", State: stateRunning, Labels: labelsFor("repo-a", runnerX)},
		{ID: "cid-x2", State: stateRunning, Labels: labelsFor("repo-a", runnerX)}, // same name, other container
	}
	m.tick(ctx)
	if m.untracked["repo-a"] != 1 || totalPhysical(m) != 2 {
		t.Fatalf("untracked=%v physical=%d, want the unadoptable container counted once and the tracked one once", m.untracked, totalPhysical(m))
	}
	demand(m.pools[1], 1)
	if err := m.schedule(ctx); err != nil {
		t.Fatal(err)
	}
	if fakes[1].createdCount() != 0 {
		t.Fatal("provisioned beyond the global limit")
	}
}

// TestTrackedRunnersAreNotDoubleCounted: runners and their containers count
// once; containers of ambiguous creations re-attached by name count once.
func TestTrackedRunnersAreNotDoubleCounted(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(4, 4), testScaleSet("repo-a", 4))
	fakes[0].live = true
	ctx := context.Background()
	demand(m.pools[0], 3)
	if err := m.schedule(ctx); err != nil {
		t.Fatal(err)
	}
	m.tick(ctx)
	if totalPhysical(m) != 3 || m.unattributed != 0 {
		t.Fatalf("physical=%d unattributed=%d, want 3 and 0", totalPhysical(m), m.unattributed)
	}
}

// TestAmbiguousCreationSurvivesRestart: an unresolved provisioning intent
// persisted before a crash keeps its reservation after the restart, so the
// restarted controller does not provision a replacement while the original
// creation may still complete. (Fails against 3230083: recovery dropped the
// record immediately.)
func TestAmbiguousCreationSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	m, fakes := newTestManager(t, testConfig(1, 1), testScaleSet("repo-a", 1))
	store, err := state.Open(dir, testInstance)
	if err != nil {
		t.Fatal(err)
	}
	m.store = store
	m.pools[0].store = store.ScaleSet("repo-a")
	store.ScaleSet("repo-a").Upsert(state.RunnerRecord{Name: "runner-inflight", Phase: state.PhaseProvisioning})
	if err := store.Flush(); err != nil {
		t.Fatal(err)
	}
	m.inventoryOK = false
	if err := m.recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := m.pools[0]
	if r, ok := c.tracker.Get("runner-inflight"); !ok || r.Phase != reconcile.PhaseProvisioning || c.tracker.Physical() != 1 {
		t.Fatalf("unresolved intent not held after restart: %+v physical=%d", r, c.tracker.Physical())
	}
	demand(c, 1)
	m.tick(context.Background())
	if fakes[0].createdCount() != 0 {
		t.Fatal("replacement provisioned while the original creation may still complete")
	}
	if recs := store.ScaleSet("repo-a").Runners(); len(recs) != 1 {
		t.Fatalf("persisted intent lost: %+v", recs)
	}
}

// TestDefiniteCreateRejectionReleasesAtOnce: a creation the daemon
// definitively rejected created nothing, so its reservation is released
// immediately (no hold).
func TestDefiniteCreateRejectionReleasesAtOnce(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(1, 1), testScaleSet("repo-a", 1))
	fakes[0].createErr = fmt.Errorf("no such image: %w", docker.ErrCreateRejected)
	demand(m.pools[0], 1)
	if err := m.schedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p := m.pools[0].tracker.Physical(); p != 0 {
		t.Fatalf("physical = %d, want a definitive rejection released at once", p)
	}
}

// TestInventoryFailureBlocksProvisioning: when the Docker inventory fails
// immediately before a scheduling pass, nothing is provisioned (accounting
// would be uncertain) and existing runners are preserved; provisioning
// resumes once an inventory succeeds again. (Fails against 3230083: a
// failed global listing did not block provisioning.)
func TestInventoryFailureBlocksProvisioning(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(3, 3), testScaleSet("repo-a", 3), testScaleSet("repo-b", 3))
	ctx := context.Background()
	if err := m.pools[1].tracker.Recover("runner-busy", cidBusy, reconcile.PhaseRunning, nowMinus(0)); err != nil {
		t.Fatal(err)
	}
	fakes[1].listResult = []container.Summary{{ID: cidBusy, State: stateRunning, Labels: labelsFor("repo-b", "runner-busy")}}

	// The inventory fails at the tick.
	fakes[0].listErr = errors.New("docker daemon unavailable")
	demand(m.pools[0], 2)
	m.tick(ctx)
	if fakes[0].createdCount() != 0 {
		t.Fatal("provisioned while the Docker inventory failed")
	}
	if m.ReadinessDetails()[ReadyDocker] || m.ReadinessDetails()[ReadyScheduler] {
		t.Fatal("docker and scheduler readiness must drop")
	}
	if _, ok := m.pools[1].tracker.Get("runner-busy"); !ok || len(fakes[1].removed) != 0 {
		t.Fatal("running runner not preserved during the inventory failure")
	}
	// A message-triggered pass refreshes accounting before provisioning;
	// that inventory fails too.
	if err := m.pools[0].handleMessage(ctx, statsMsg(2)); err != nil {
		t.Fatal(err)
	}
	if fakes[0].createdCount() != 0 {
		t.Fatal("message-triggered pass provisioned without a complete inventory")
	}
	// Docker recovers: provisioning resumes automatically.
	fakes[0].listErr = nil
	m.tick(ctx)
	if fakes[0].createdCount() != 2 {
		t.Fatalf("created = %d after the inventory recovered, want 2", fakes[0].createdCount())
	}
	if !m.ReadinessDetails()[ReadyDocker] {
		t.Fatal("docker readiness not restored")
	}
}

// TestReducedGlobalLimitWithUnattributedPreservesJobs: a reduced limit plus
// an unattributed container never terminates running jobs and admits
// nothing new.
func TestReducedGlobalLimitWithUnattributedPreservesJobs(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(1, 1), testScaleSet("repo-a", 2))
	ctx := context.Background()
	a := m.pools[0]
	if err := a.tracker.Recover("runner-busy", cidBusy, reconcile.PhaseRunning, nowMinus(0)); err != nil {
		t.Fatal(err)
	}
	fakes[0].listResult = []container.Summary{{ID: cidBusy, State: stateRunning, Labels: labelsFor("repo-a", "runner-busy")}}
	m.daemon.(*fakeDaemon).extra = []container.Summary{{ID: cidX, State: stateRunning, Labels: labelsFor("removed", runnerX)}}
	demand(a, 3)
	m.tick(ctx)
	if fakes[0].createdCount() != 0 || len(fakes[0].removed) != 0 {
		t.Fatalf("created=%d removed=%v over a reduced limit", fakes[0].createdCount(), fakes[0].removed)
	}
	// The advertisement never exceeds what GitHub already assigned (3), so
	// nothing new is admitted, and no probe is granted over capacity.
	if got := a.Advertised(); got > 3 {
		t.Fatalf("advertised %d beyond the already assigned jobs", got)
	}
	if g := m.metrics.Global(); g.ProbeSlots != 0 || g.Quarantined != 1 || g.OverCapacity != 1 {
		t.Fatalf("probes=%d quarantined=%d over=%d, want 0/1/1", g.ProbeSlots, g.Quarantined, g.OverCapacity)
	}
}
