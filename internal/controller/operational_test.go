package controller

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/docker/docker/api/types/container"
	gh "github.com/xmrflipflop/github-runner-autoscaler/internal/github"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/reconcile"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/state"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/telemetry"
)

// --- P2.1: failure isolation in the shared event loop -----------------------

// slowRegistry answers every status lookup after a delay.
type slowRegistry struct {
	fakeRegistry
	delay time.Duration
}

func (s *slowRegistry) RunnerStatus(ctx context.Context, name string) (gh.RunnerStatus, error) {
	time.Sleep(s.delay)
	return s.fakeRegistry.RunnerStatus(ctx, name)
}

// TestSlowScaleSetDoesNotMonopoliseEventLoop: one scale set's GitHub calls
// are consistently slow (many unconfirmed runners, each lookup slow). Its
// maintenance work per event-loop operation is bounded by the per-pass
// budget, so another scale set's pending message is processed promptly and
// the remaining lookups are deferred, not skipped forever.
func TestSlowScaleSetDoesNotMonopoliseEventLoop(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(30, 30), testScaleSet("repo-a", 20), testScaleSet("repo-b", 5))
	m.githubPassBudget = 100 * time.Millisecond
	m.reconcileInterval = time.Hour // ticks driven by the test
	a, b := m.pools[0], m.pools[1]
	slow := &slowRegistry{fakeRegistry: fakeRegistry{def: offline}, delay: 40 * time.Millisecond}
	a.SetRunnerRegistry(slow)
	var list []container.Summary
	for i := range 20 {
		name := "runner-a" + string(rune('a'+i))
		if err := a.tracker.Add(&reconcile.Runner{Name: name, Phase: reconcile.PhaseProvisioning, ContainerID: "cid-" + name, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		list = append(list, container.Summary{ID: "cid-" + name, State: stateRunning, Labels: labelsFor("repo-a", name)})
	}
	fakes[0].listResult = list
	fakes[1].live = true

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.eventLoop(ctx)

	// Several consecutive slow passes of repo-a (ticks) while repo-b has
	// pending work.
	var wg sync.WaitGroup
	tickDurations := make([]time.Duration, 3)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range tickDurations {
			start := time.Now()
			_ = m.do(ctx, opTick, func() error { m.tick(ctx); return nil })
			tickDurations[i] = time.Since(start)
		}
	}()
	time.Sleep(10 * time.Millisecond)
	start := time.Now()
	if err := b.Scale(ctx, statsMsg(1)); err != nil {
		t.Fatal(err)
	}
	waited := time.Since(start)
	wg.Wait()
	for i, d := range tickDurations {
		// budget + one in-flight lookup + bookkeeping, far below 20 x 40ms.
		if d > 400*time.Millisecond {
			t.Fatalf("tick %d took %s, want it bounded by the per-pass budget", i, d)
		}
	}
	if waited > 600*time.Millisecond {
		t.Fatalf("repo-b's message waited %s behind repo-a's slow GitHub calls", waited)
	}
	if fakes[1].createdCount() != 1 {
		t.Fatalf("repo-b's message not processed: created %d", fakes[1].createdCount())
	}
	slow.mu.Lock()
	calls := slow.calls
	slow.mu.Unlock()
	if calls >= 20*3 || calls == 0 {
		t.Fatalf("status lookups = %d, want some deferred by the budget but progress made", calls)
	}
	if m.metrics.EventLoopMax(telemetry.OpTick) == 0 || m.metrics.EventLoopMax(telemetry.OpMessage) == 0 {
		t.Fatal("event-loop latency not recorded")
	}
}

// --- P2.2: stale demand after session reconnection ---------------------------

// TestStaleDemandAfterReconnect: scale set A loses its session with
// non-zero assigned demand; a replacement session connects; scale set B
// triggers a global scheduling pass before A's initial statistics arrive.
// Nothing is provisioned or retired for A from its previous demand; A
// resumes on fresh statistics; existing running jobs survive. (Fails
// against 3230083: the previous session's statistics stayed cached and
// drove provisioning.)
func TestStaleDemandAfterReconnect(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(4, 4), testScaleSet("repo-a", 4), testScaleSet("repo-b", 4))
	ctx := context.Background()
	a, b := m.pools[0], m.pools[1]
	if err := a.tracker.Recover("runner-busy", cidBusy, reconcile.PhaseRunning, nowMinus(0)); err != nil {
		t.Fatal(err)
	}
	fakes[0].listResult = []container.Summary{{ID: cidBusy, State: stateRunning, Labels: labelsFor("repo-a", "runner-busy")}}
	a.setSession(newFakeSession(nil))
	// A's session reported 3 assigned jobs while A was backing off.
	a.mu.Lock()
	a.lastStats = &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 3}
	a.provisionFailures, a.lastProvisionFailure = 1, time.Now()
	a.mu.Unlock()

	// Session A disconnects; a replacement connects.
	a.markSessionDown(errors.New("connection reset"))
	a.setSession(newFakeSession(nil))
	a.mu.Lock()
	a.provisionFailures = 0
	a.mu.Unlock()
	if a.Health().Session {
		t.Fatal("replacement session reported healthy before its initial statistics")
	}
	// B's message triggers a global pass before A's initial statistics.
	if err := b.handleMessage(ctx, statsMsg(1)); err != nil {
		t.Fatal(err)
	}
	m.tick(ctx)
	if fakes[0].createdCount() != 0 {
		t.Fatalf("repo-a provisioned %d runner(s) from its previous session's demand", fakes[0].createdCount())
	}
	if _, ok := a.tracker.Get("runner-busy"); !ok {
		t.Fatal("running job lost across the reconnect")
	}
	// A's initial statistics arrive: 1 assigned (the running job).
	if err := a.handleMessage(ctx, &scaleset.RunnerScaleSetMessage{MessageID: -1, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2}}); err != nil {
		t.Fatal(err)
	}
	if fakes[0].createdCount() != 1 {
		t.Fatalf("created %d after fresh statistics, want 1 (2 assigned, 1 running)", fakes[0].createdCount())
	}
	if !a.Health().Session {
		t.Fatal("session not healthy after its initial statistics")
	}
}

// TestStaleDemandNeverRetires: an idle runner is not retired as surplus
// from a disconnected session's statistics.
func TestStaleDemandNeverRetires(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(4, 4), testScaleSet("repo-a", 4))
	a := m.pools[0]
	fakes[0].live = true
	demand(a, 1)
	if err := m.schedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	observeNow(t, a, fakes[0], nil)
	// The stale statistics would say 0 assigned (surplus).
	a.mu.Lock()
	a.lastStats = &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 0}
	a.mu.Unlock()
	a.markSessionDown(errors.New("gone"))
	m.tick(context.Background())
	if len(fakes[0].removed) != 0 {
		t.Fatal("idle runner retired from a disconnected session's statistics")
	}
}

// --- P2.3: explicit state persistence failure policy -------------------------

func diskStore(t *testing.T, m *Manager) string {
	t.Helper()
	dir := t.TempDir()
	store, err := state.Open(dir, testInstance)
	if err != nil {
		t.Fatal(err)
	}
	m.store = store
	for _, c := range m.pools {
		c.store = store.ScaleSet(c.ss.ID)
	}
	return dir
}

// TestStateWriteFailureBeforeDockerCleanup: the cleanup intent cannot be
// written; the confirmed-safe removal proceeds (idempotent, recoverable from
// inventory), state is marked unhealthy at once, new provisioning is
// blocked, and both recover automatically once a write succeeds.
func TestStateWriteFailureBeforeDockerCleanup(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(3, 3), testScaleSet("repo-a", 3))
	dir := diskStore(t, m)
	a := m.pools[0]
	ctx := context.Background()
	fakes[0].live = true
	demand(a, 1)
	if err := m.schedule(ctx); err != nil {
		t.Fatal(err)
	}
	name := ""
	for n := range a.tracker.All() {
		name = n
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	a.handleJobCompleted(ctx, &scaleset.JobCompleted{RunnerName: name, Result: testResultOK})
	if fakes[0].removedCount() != 1 {
		t.Fatal("confirmed-safe cleanup did not proceed")
	}
	if m.ReadinessDetails()[ReadyState] {
		t.Fatal("state not marked unhealthy immediately")
	}
	// New demand: provisioning is blocked while state is unwritable.
	if err := a.handleMessage(ctx, statsMsg(2)); err == nil {
		t.Log("pass reported no error")
	}
	if fakes[0].createdCount() != 1 {
		t.Fatalf("created %d while state is unwritable, want none beyond the first", fakes[0].createdCount())
	}
	// Persistence available again: recovers automatically.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := m.schedule(ctx); err != nil {
		t.Fatal(err)
	}
	if !m.ReadinessDetails()[ReadyState] || fakes[0].createdCount() != 3 {
		t.Fatalf("state healthy=%v created=%d after recovery, want true and 3", m.ReadinessDetails()[ReadyState], fakes[0].createdCount())
	}
	reloaded, err := state.Open(dir, testInstance)
	if err != nil {
		t.Fatal(err)
	}
	if recs := reloaded.ScaleSet("repo-a").Runners(); len(recs) != 2 {
		t.Fatalf("on-disk records = %v, want the 2 new runners", recs)
	}
}

// TestStateWriteFailureBeforeDeregistration: the pending deregistration
// cannot be written; the ownership-checked, idempotent deregistration still
// proceeds, a failed one stays pending in memory and is persisted once
// state is writable again.
func TestStateWriteFailureBeforeDeregistration(t *testing.T) {
	m, _ := newTestManager(t, testConfig(2, 2), testScaleSet("repo-a", 2))
	dir := diskStore(t, m)
	a := m.pools[0]
	reg := &fakeRegistry{def: absent, deregErr: errors.New("GitHub 502")}
	a.SetRunnerRegistry(reg)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	a.releaseIdentity(context.Background(), runnerX)
	if reg.deregCalls != 1 {
		t.Fatalf("deregistration attempts = %d, want it to proceed", reg.deregCalls)
	}
	if _, ok := a.pendingDeregister[runnerX]; !ok {
		t.Fatal("failed deregistration lost")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := m.schedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	reloaded, err := state.Open(dir, testInstance)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.ScaleSet("repo-a").PendingDeregistrations(); len(got) != 1 || got[0] != runnerX {
		t.Fatalf("pending deregistrations on disk = %v", got)
	}
}

// TestCrashAfterExternalCleanupRecovers: the controller crashed after
// removing a container whose cleaning intent never reached the disk. The
// older on-disk record still references the runner; the restart finds its
// container gone, drops the record and releases the identity.
func TestCrashAfterExternalCleanupRecovers(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(2, 2), testScaleSet("repo-a", 2))
	dir := diskStore(t, m)
	m.store.ScaleSet("repo-a").Upsert(state.RunnerRecord{Name: runnerGone, ContainerID: "cid-gone", Phase: state.PhaseIdle})
	if err := m.store.Flush(); err != nil {
		t.Fatal(err)
	}
	// Restart: a new controller over the same directory; the container was
	// removed before the crash.
	m2, fakes2 := newTestManager(t, testConfig(2, 2), testScaleSet("repo-a", 2))
	_ = fakes
	store, err := state.Open(dir, testInstance)
	if err != nil {
		t.Fatal(err)
	}
	m2.store = store
	m2.pools[0].store = store.ScaleSet("repo-a")
	reg := &fakeRegistry{def: absent}
	m2.pools[0].SetRunnerRegistry(reg)
	if err := m2.recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m2.pools[0].tracker.Physical() != 0 || fakes2[0].removedCount() != 0 {
		t.Fatal("stale record not dropped")
	}
	// The identity it may have left registered is released (the scale set
	// is resolved in this fixture; otherwise it would stay pending).
	if got := reg.deregs(); len(got) != 1 || got[0] != runnerGone {
		t.Fatalf("deregistered %v, want the stale runner's identity", got)
	}
}

// --- P2.4: re-resolve replaced remote scale sets -----------------------------

type fakeVerifier struct {
	mu     sync.Mutex
	exists bool
	err    error
	calls  int
}

func (v *fakeVerifier) VerifyScaleSet(context.Context, int) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.calls++
	return v.exists, v.err
}

// TestRemoteScaleSetReplacement: the remote scale set disappears while the
// controller runs. A transient error changes nothing; a definitive "absent"
// invalidates the identity (unhealthy, no provisioning, demand invalidated,
// runners preserved and counted); re-resolution to a recreated scale set
// with a different ID fails closed while runners of the original remain;
// once drained, the empty scale set adopts the replacement; the other scale
// set keeps operating throughout.
func TestRemoteScaleSetReplacement(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(4, 4), testScaleSet("repo-a", 2), testScaleSet("repo-b", 2))
	a, b := m.pools[0], m.pools[1]
	m.store.SetIdentity("repo-a", state.Identity{GitHubURL: a.ss.Scope.Key(), Name: a.ss.Name, RemoteID: 1})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.eventLoop(ctx)
	if err := a.tracker.Recover("runner-busy", cidBusy, reconcile.PhaseRunning, nowMinus(0)); err != nil {
		t.Fatal(err)
	}
	fakes[0].listResult = []container.Summary{{ID: cidBusy, State: stateRunning, Labels: labelsFor("repo-a", "runner-busy")}}
	v := &fakeVerifier{err: errors.New("rate limited")}
	a.verifier = v

	// Transient: nothing changes.
	m.verifyRemote(ctx, a)
	if a.ScaleSetID() != 1 {
		t.Fatal("transient error invalidated the identity")
	}
	// Definitive: the remote scale set is gone.
	v.mu.Lock()
	v.err, v.exists = nil, false
	v.mu.Unlock()
	demand(a, 2)
	m.verifyRemote(ctx, a)
	if a.ScaleSetID() != 0 || a.Health().Healthy() || a.statistics() != nil {
		t.Fatalf("identity not invalidated: id=%d health=%+v", a.ScaleSetID(), a.Health())
	}
	if a.tracker.Physical() != 1 {
		t.Fatal("runners of the old identity not preserved")
	}
	// Other scale sets continue.
	if err := m.do(ctx, opMessage, func() error { return b.handleMessage(ctx, statsMsg(2)) }); err != nil {
		t.Fatal(err)
	}
	if fakes[1].createdCount() != 2 || fakes[0].createdCount() != 0 {
		t.Fatalf("created a=%d b=%d", fakes[0].createdCount(), fakes[1].createdCount())
	}
	// Recreated with a different ID: refused while the old runner remains.
	rs := &scaleset.RunnerScaleSet{ID: 2, Name: testScaleSetName}
	if err := m.do(ctx, opControl, func() error { return a.resolve(ctx, rs) }); err == nil {
		t.Fatal("replacement adopted while runners of the original identity remain")
	}
	// The old runner drains (job completed, container removed).
	fakes[0].listResult = nil
	if err := m.do(ctx, opControl, func() error {
		a.handleJobCompleted(ctx, &scaleset.JobCompleted{RunnerName: "runner-busy", Result: testResultOK})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.do(ctx, opControl, func() error { return a.resolve(ctx, rs) }); err != nil {
		t.Fatalf("empty scale set did not adopt the replacement: %v", err)
	}
	if sec, _ := m.store.Section("repo-a"); sec.RemoteID != 2 || a.ScaleSetID() != 2 {
		t.Fatalf("replacement not recorded: %+v", sec.Identity)
	}
}
