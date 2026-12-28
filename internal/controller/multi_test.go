package controller

import (
	"context"
	"errors"
	"math/rand"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/docker/docker/api/types/container"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/docker"
	gh "github.com/xmrflipflop/github-runner-autoscaler/internal/github"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/reconcile"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/state"
)

// threeRepos is the specification example: global 4, repo-a 3, repo-b 2,
// repo-c 1.
func threeRepos(t *testing.T) (*Manager, []*fakeProvisioner) {
	t.Helper()
	return newTestManager(t, testConfig(4, 4), testScaleSet("repo-a", 3), testScaleSet("repo-b", 2), testScaleSet("repo-c", 1))
}

func statsMsg(assigned int) *scaleset.RunnerScaleSetMessage {
	return &scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: assigned}}
}

// demand records statistics for a scale set without scheduling.
func demand(c *Controller, assigned int) {
	c.mu.Lock()
	c.lastStats = &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: assigned}
	c.mu.Unlock()
}

func physical(m *Manager) []int {
	out := make([]int, len(m.pools))
	for i, c := range m.pools {
		out[i] = c.tracker.Physical()
	}
	return out
}

func labelsFor(localID, runner string) map[string]string {
	l := managedLabels(runner)
	l[testLabelLocalID] = localID
	return l
}

// --- Global and per-scale-set capacity -------------------------------------

func TestMultiSpecAllocation(t *testing.T) {
	m, _ := threeRepos(t)
	for _, c := range m.pools {
		demand(c, 10)
	}
	if err := m.schedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := physical(m); got[0] != 2 || got[1] != 1 || got[2] != 1 {
		t.Fatalf("allocation = %v, want [2 1 1] (global 4, never the per-scale-set sum 6)", got)
	}
}

func TestMultiWorkConserving(t *testing.T) {
	m, _ := threeRepos(t)
	// Only repo-b has demand: it uses otherwise unused capacity up to its
	// own limit.
	if err := m.pools[1].handleMessage(context.Background(), statsMsg(5)); err != nil {
		t.Fatal(err)
	}
	if got := physical(m); got[1] != 2 || got[0]+got[2] != 0 {
		t.Fatalf("allocation = %v, want repo-b at its limit 2", got)
	}
	// Then repo-a gets the remaining global capacity (2), not its limit (3).
	if err := m.pools[0].handleMessage(context.Background(), statsMsg(5)); err != nil {
		t.Fatal(err)
	}
	if got := physical(m); got[0] != 2 || got[1] != 2 {
		t.Fatalf("allocation = %v, want repo-a limited by the global remainder", got)
	}
}

// TestMultiNoStarvationUnderSustainedDemand verifies freed capacity rotates
// between two scale sets that both keep submitting jobs, even when every
// freed slot comes from the same scale set: without the rotating cursor the
// first scale set would re-take every slot it frees.
func TestMultiNoStarvationUnderSustainedDemand(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(2, 2), testScaleSet("repo-a", 2), testScaleSet("repo-b", 2))
	ctx := context.Background()
	a, b := m.pools[0], m.pools[1]
	demand(a, 50)
	demand(b, 50)
	if err := m.schedule(ctx); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 20; round++ {
		// A runner completes its job, preferably one of repo-a.
		victim := a
		if victim.tracker.Physical() == 0 {
			victim = b
		}
		var name string
		for n := range victim.tracker.All() {
			name = n
			break
		}
		victim.handleJobCompleted(ctx, &scaleset.JobCompleted{RunnerName: name})
		if err := m.schedule(ctx); err != nil {
			t.Fatal(err)
		}
		if got := physical(m); got[0]+got[1] > 2 {
			t.Fatalf("round %d: global limit exceeded: %v", round, got)
		}
	}
	servedA, servedB := fakes[0].createdCount(), fakes[1].createdCount()
	if servedA < 8 || servedB < 8 {
		t.Fatalf("runners created: repo-a %d, repo-b %d: one scale set starved the other", servedA, servedB)
	}
	if fakes[0].counter.max() > 2 {
		t.Fatalf("%d containers existed at once, global limit 2", fakes[0].counter.max())
	}
}

// TestMultiWarmPoolYieldsToQueuedJobs verifies min_idle_runners is a
// warm-pool target, not a reservation: when another scale set has waiting
// jobs and the global limit is reached, idle warm runners are withdrawn
// safely (GitHub confirms not busy, then deregistration, then removal) and
// the capacity goes to the waiting jobs.
func TestMultiWarmPoolYieldsToQueuedJobs(t *testing.T) {
	warm := testScaleSet("warm", 2)
	warm.MinIdleRunners = 2
	m, _ := newTestManager(t, testConfig(2, 2), warm, testScaleSet("jobs", 2))
	ctx := context.Background()
	w, j := m.pools[0], m.pools[1]
	// The warm pool fills the whole global capacity.
	if err := w.handleMessage(ctx, statsMsg(0)); err != nil {
		t.Fatal(err)
	}
	if got := physical(m); got[0] != 2 {
		t.Fatalf("warm pool = %v, want 2 idle runners", got)
	}
	for name := range w.tracker.All() {
		w.tracker.AgeStart(name, time.Hour) // oldest first selection
	}
	// Queued jobs arrive for the other scale set.
	if err := j.handleMessage(ctx, statsMsg(1)); err != nil {
		t.Fatal(err)
	}
	// The yielded runner is removed in this pass; the next pass (tick or
	// message) grants the freed slot to the waiting job.
	if err := m.schedule(ctx); err != nil {
		t.Fatal(err)
	}
	if got := physical(m); got[1] != 1 || got[0] != 1 {
		t.Fatalf("allocation = %v, want one warm runner withdrawn for the queued job", got)
	}
	reg := w.registryLookup.(*fakeRegistry)
	if len(reg.deregs()) != 1 {
		t.Fatalf("withdrawn runners = %v, want exactly one, deregistered before removal", reg.deregs())
	}
}

func TestMultiAmbiguousAndFailedProvisioningCapacity(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(1, 1), testScaleSet("repo-a", 1), testScaleSet("repo-b", 1))
	ctx := context.Background()
	a, b := m.pools[0], m.pools[1]

	// An ambiguous creation (error without a container ID) holds the global
	// slot: repo-b cannot use it until reconciliation resolves it.
	fakes[0].createErr = errors.New("daemon connection reset")
	if err := a.handleMessage(ctx, statsMsg(1)); err != nil {
		t.Fatal(err)
	}
	if err := b.handleMessage(ctx, statsMsg(1)); err != nil {
		t.Fatal(err)
	}
	if got := physical(m); got[0] != 1 || got[1] != 0 {
		t.Fatalf("allocation = %v, want the ambiguous creation to hold the only slot", got)
	}
	// One listing without the container is not proof of absence: the slot
	// stays held.
	fakes[0].createErr = nil
	if err := reconcileFromDocker(a, ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.schedule(ctx); err != nil {
		t.Fatal(err)
	}
	if got := physical(m); got[0] != 1 || got[1] != 0 {
		t.Fatalf("allocation = %v, want the ambiguous creation still holding the slot", got)
	}
	// After the hold window and repeated inventories without it, the
	// creation is confirmed absent: capacity and the identity GitHub may
	// have created are released, and the slot is reused.
	for name := range a.tracker.All() {
		a.tracker.AgeAmbiguous(name, ambiguousCreateHold)
	}
	if err := reconcileFromDocker(a, ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.schedule(ctx); err != nil {
		t.Fatal(err)
	}
	got := physical(m)
	if got[0]+got[1] != 1 {
		t.Fatalf("allocation = %v, want the released slot reused", got)
	}

	// A failed JIT request holds no container: capacity is released at once
	// and repo-a backing off never blocks repo-b.
	m2, _ := newTestManager(t, testConfig(1, 1), testScaleSet("repo-a", 1), testScaleSet("repo-b", 1))
	m2.pools[0].SetJITProvider(&flakyJIT{failures: 100})
	if err := m2.pools[0].handleMessage(ctx, statsMsg(1)); err != nil {
		t.Fatal(err)
	}
	if err := m2.pools[1].handleMessage(ctx, statsMsg(1)); err != nil {
		t.Fatal(err)
	}
	if got := physical(m2); got[0] != 0 || got[1] != 1 {
		t.Fatalf("allocation = %v, want repo-b served while repo-a backs off", got)
	}
}

func TestMultiCleaningAndUnknownRetainCapacity(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(2, 2), testScaleSet("repo-a", 2), testScaleSet("repo-b", 2))
	ctx := context.Background()
	a, b := m.pools[0], m.pools[1]
	if err := a.tracker.Recover("runner-unknown", "cid-u", reconcile.PhaseUnknown, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := a.tracker.Recover("runner-clean", "cid-c", reconcile.PhaseCleaning, time.Now()); err != nil {
		t.Fatal(err)
	}
	fakes[0].removeErr = errors.New("daemon busy")
	if err := b.handleMessage(ctx, statsMsg(2)); err != nil {
		t.Fatal(err)
	}
	if got := physical(m); got[1] != 0 {
		t.Fatalf("allocation = %v, want no capacity while repo-a's unknown and cleaning runners hold it", got)
	}
	// Cleanup confirmed: exactly one slot is released.
	fakes[0].removeErr = nil
	a.retryCleanup(ctx)
	if err := m.schedule(ctx); err != nil {
		t.Fatal(err)
	}
	if got := physical(m); got[1] != 1 || got[0] != 1 {
		t.Fatalf("allocation = %v, want one slot released by the confirmed removal", got)
	}
}

// TestMultiReducedGlobalLimitPreservesRunningJobs simulates a restart with
// a reduced global limit: running jobs are never terminated, provisioning
// stops, and over-capacity is reported.
func TestMultiReducedGlobalLimitPreservesRunningJobs(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(4, 4), testScaleSet("repo-a", 4), testScaleSet("repo-b", 4))
	for _, f := range fakes {
		f.live = true
	}
	ctx := context.Background()
	a, b := m.pools[0], m.pools[1]
	if err := a.handleMessage(ctx, statsMsg(3)); err != nil {
		t.Fatal(err)
	}
	for name := range a.tracker.All() {
		if err := a.tracker.MarkRunning(name, "job-"+name); err != nil {
			t.Fatal(err)
		}
	}
	m.cfg.Global.MaxRunners = 2
	if err := b.handleMessage(ctx, statsMsg(2)); err != nil {
		t.Fatal(err)
	}
	m.tick(ctx)
	if got := physical(m); got[0] != 3 || got[1] != 0 {
		t.Fatalf("allocation = %v, want the 3 running jobs preserved and nothing provisioned", got)
	}
	if len(fakes[0].removed) != 0 {
		t.Fatalf("running runners removed: %v", fakes[0].removed)
	}
	if out := m.metrics.Render(); !strings.Contains(out, "github_runner_autoscaler_global_over_capacity_runners 1") {
		t.Fatalf("over-capacity not reported:\n%s", out)
	}
}

// TestMultiConcurrentSessionsNeverOverReserve drives three scale sets
// through their own supervisors and the REAL upstream listener at the same
// time, with fluctuating demand, job events and container crashes, under the
// race detector. The global and every per-scale-set limit must hold for
// physically existing containers, and the capacity the sessions advertise
// must never jointly exceed the free capacity by more than one probe slot
// per scale set.
func TestMultiConcurrentSessionsNeverOverReserve(t *testing.T) {
	m, fakes := threeRepos(t)
	m.reconcileInterval = time.Millisecond
	for _, f := range fakes {
		f.live = true
	}
	sessions := map[string]*fakeSession{}
	var crashes atomic.Int32
	for i, c := range m.pools {
		f := fakes[i]
		rng := rand.New(rand.NewSource(int64(i) + 10)) //nolint:gosec // deterministic test data
		n := 0
		sessions[c.ss.ID] = newFakeSession(func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
			if n >= 200 {
				return nil, errScriptDone
			}
			n++
			msg := &scaleset.RunnerScaleSetMessage{
				MessageID:  n,
				Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: rng.Intn(5)},
			}
			if rng.Intn(5) == 0 {
				msg.JobAvailableMessages = append(msg.JobAvailableMessages, &scaleset.JobAvailable{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: int64(n)}})
			}
			f.mu.Lock()
			for name, id := range f.created {
				if _, alive := f.containers[id]; !alive {
					continue
				}
				switch rng.Intn(4) {
				case 0:
					msg.JobStartedMessages = append(msg.JobStartedMessages, &scaleset.JobStarted{RunnerName: name})
				case 1:
					msg.JobCompletedMessages = append(msg.JobCompletedMessages, &scaleset.JobCompleted{RunnerName: name})
				}
			}
			f.mu.Unlock()
			time.Sleep(50 * time.Microsecond)
			return msg, nil
		})
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		rng := rand.New(rand.NewSource(99)) //nolint:gosec // deterministic test data
		for {
			select {
			case <-stop:
				return
			default:
			}
			f := fakes[rng.Intn(len(fakes))]
			f.mu.Lock()
			var ids []string
			for id := range f.containers {
				ids = append(ids, id)
			}
			f.mu.Unlock()
			if len(ids) > 0 && rng.Intn(4) == 0 {
				f.setState(ids[rng.Intn(len(ids))], "exited")
				crashes.Add(1)
			}
			_ = m.ReadinessDetails()
			_ = m.ScaleSetHealth()
			_ = m.metrics.Render()
			time.Sleep(100 * time.Microsecond)
		}
	}()
	err := serveWith(t, m, sessions, 60*time.Second)
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if got := fakes[0].counter.max(); got > m.cfg.Global.MaxRunners {
		t.Fatalf("global limit %d exceeded: %d containers existed at once", m.cfg.Global.MaxRunners, got)
	}
	for i, c := range m.pools {
		fakes[i].mu.Lock()
		maxLive := fakes[i].maxLive
		created := len(fakes[i].created)
		fakes[i].mu.Unlock()
		if maxLive > c.ss.MaxRunners {
			t.Fatalf("%s: limit %d exceeded: %d containers at once", c.ss.ID, c.ss.MaxRunners, maxLive)
		}
		if created == 0 {
			t.Fatalf("%s: no runner was ever provisioned", c.ss.ID)
		}
		for _, capacity := range sessions[c.ss.ID].maxCapacities() {
			if capacity > c.ss.MaxRunners {
				t.Fatalf("%s advertised %d above its limit %d", c.ss.ID, capacity, c.ss.MaxRunners)
			}
		}
		if len(sessions[c.ss.ID].acquired) == 0 {
			t.Fatalf("%s: no job was acquired through its own session", c.ss.ID)
		}
	}
	if crashes.Load() == 0 {
		t.Fatal("test exercised no crashes")
	}
}

// TestMultiAdvertisementSharesFreeCapacity verifies that idle sessions
// jointly advertise the free global capacity once, not the global capacity
// each, through the real listener.
func TestMultiAdvertisementSharesFreeCapacity(t *testing.T) {
	m, _ := threeRepos(t)
	sessions := map[string]*fakeSession{}
	for _, c := range m.pools {
		polls := 0
		sessions[c.ss.ID] = newFakeSession(func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
			polls++
			if polls > 2 {
				return nil, errScriptDone
			}
			return nil, nil // idle long poll
		})
	}
	if err := serveWith(t, m, sessions, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, c := range m.pools {
		caps := sessions[c.ss.ID].maxCapacities()
		last := caps[len(caps)-1]
		if last > c.ss.MaxRunners {
			t.Fatalf("%s advertises %d above its limit", c.ss.ID, last)
		}
		total += last
	}
	if total != m.cfg.Global.MaxRunners {
		t.Fatalf("idle sessions advertise %d in total, want the free global capacity %d (not the sum of limits)", total, m.cfg.Global.MaxRunners)
	}
}

// --- Failure isolation ------------------------------------------------------

// TestMultiSessionFailureIsolation verifies that one scale set whose GitHub
// side fails (registration and sessions) never stops the others: its
// supervisor retries with backoff, readiness is degraded, not lost, and the
// healthy scale set keeps provisioning.
func TestMultiSessionFailureIsolation(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(4, 4), testScaleSet("broken", 2), testScaleSet("healthy", 2))
	broken, healthy := m.pools[0], m.pools[1]
	broken.scaleSetID = 0 // must resolve first
	var attempts atomic.Int32
	broken.resolver = resolverFunc(func(context.Context) (*scaleset.RunnerScaleSet, error) {
		attempts.Add(1)
		return nil, errors.New("401 Unauthorized: installation token request failed")
	})
	m.MarkReady()
	session := newFakeSession(func(_ context.Context, lastID, _ int) (*scaleset.RunnerScaleSetMessage, error) {
		if lastID >= 3 && attempts.Load() >= 3 {
			return nil, errScriptDone
		}
		if lastID >= 3 {
			time.Sleep(time.Millisecond)
			return nil, nil // idle poll while the broken scale set retries
		}
		return &scaleset.RunnerScaleSetMessage{MessageID: lastID + 1, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2}}, nil
	})
	if err := serveWith(t, m, map[string]*fakeSession{"healthy": session}, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if attempts.Load() < 3 {
		t.Fatalf("registration attempts = %d, want retries with backoff", attempts.Load())
	}
	if fakes[1].createdCount() != 2 {
		t.Fatalf("healthy scale set provisioned %d runners, want 2", fakes[1].createdCount())
	}
	h := broken.Health()
	if h.Resolved || !strings.Contains(h.Error, "401") {
		t.Fatalf("broken scale set health = %+v", h)
	}
	if !m.Degraded() {
		t.Fatal("an unhealthy scale set must be reported as degraded")
	}
	_ = healthy
}

// TestMultiSessionReconnectKeepsReservations verifies a session that fails
// mid-way is replaced without losing the scale set's tracked runners.
func TestMultiSessionReconnectKeepsReservations(t *testing.T) {
	m, _ := newTestManager(t, testConfig(2, 2), testScaleSet("repo-a", 2))
	c := m.pools[0]
	var opened atomic.Int32
	first := newFakeSession(func(_ context.Context, lastID, _ int) (*scaleset.RunnerScaleSetMessage, error) {
		if lastID == 0 {
			return &scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2}}, nil
		}
		return nil, errors.New("session expired")
	})
	second := newFakeSession(func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
		return nil, errScriptDone
	})
	second.stats = scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2}
	m.openSession = func(context.Context, *Controller) (messageSession, error) {
		if opened.Add(1) == 1 {
			return first, nil
		}
		return second, nil
	}
	m.sessionBackoff = func(int) time.Duration { return time.Millisecond }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.serve(ctx) }()
	select {
	case <-second.done:
	case <-time.After(10 * time.Second):
		t.Fatal("session was not replaced")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if c.tracker.Physical() != 2 {
		t.Fatalf("physical = %d after reconnect, want the 2 runners kept (no duplicate provisioning)", c.tracker.Physical())
	}
	if !first.closed {
		t.Fatal("failed session not closed")
	}
}

// TestMultiGitHubTimeoutDoesNotStallOthers verifies that a timed-out GitHub
// call suspends further calls of that scale set only.
func TestMultiGitHubTimeoutDoesNotStallOthers(t *testing.T) {
	m, _ := newTestManager(t, testConfig(4, 4), testScaleSet("slow", 2), testScaleSet("fast", 2))
	ctx := context.Background()
	slow, fast := m.pools[0], m.pools[1]
	slowReg := &fakeRegistry{def: offline, err: context.DeadlineExceeded}
	slow.SetRunnerRegistry(slowReg)
	if err := slow.handleMessage(ctx, statsMsg(2)); err != nil {
		t.Fatal(err)
	}
	callsAfterFirst := slowReg.calls
	// Further status checks of the slow scale set are suspended (no new
	// calls) and recorded as failed lookups; nothing is removed.
	for name := range slow.tracker.All() {
		delete(slow.statusChecks, name)
		slow.observeRunner(ctx, name)
		if r, _ := slow.tracker.Get(name); !r.LookupFailing {
			t.Fatal("suspended lookup must count as failed")
		}
	}
	if slowReg.calls != callsAfterFirst {
		t.Fatalf("calls = %d, want no further calls while suspended", slowReg.calls)
	}
	if err := fast.handleMessage(ctx, statsMsg(2)); err != nil {
		t.Fatal(err)
	}
	if fast.tracker.Physical() != 2 || fast.githubDegraded() {
		t.Fatal("the other scale set must be unaffected")
	}
}

func TestMultiDockerInterruption(t *testing.T) {
	m, fakes := threeRepos(t)
	ctx := context.Background()
	fakes[0].listErr = errors.New("docker daemon unreachable")
	m.tick(ctx)
	if m.ReadinessDetails()[ReadyDocker] {
		t.Fatal("Docker interruption must clear docker readiness")
	}
	fakes[0].listErr = nil
	m.tick(ctx)
	if !m.ReadinessDetails()[ReadyDocker] {
		t.Fatal("Docker readiness must recover")
	}
}

func TestMultiStaleAndForeignJobEvents(t *testing.T) {
	m, _ := newTestManager(t, testConfig(4, 4), testScaleSet("repo-a", 2), testScaleSet("repo-b", 2))
	ctx := context.Background()
	a, b := m.pools[0], m.pools[1]
	if err := b.handleMessage(ctx, statsMsg(1)); err != nil {
		t.Fatal(err)
	}
	var bRunner string
	for n := range b.tracker.All() {
		bRunner = n
	}
	// A completion for repo-b's runner delivered on repo-a's session (or a
	// stale event) never touches repo-b's runner.
	msg := &scaleset.RunnerScaleSetMessage{MessageID: 2, JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: bRunner}}}
	if err := a.handleMessage(ctx, msg); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.tracker.Get(bRunner); !ok {
		t.Fatal("an event on another scale set's session removed the runner")
	}
	// Duplicate completions on the right session are idempotent.
	msg = &scaleset.RunnerScaleSetMessage{MessageID: 3, JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: bRunner}, {RunnerName: bRunner}}}
	if err := b.handleMessage(ctx, msg); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.tracker.Get(bRunner); ok {
		t.Fatal("completion not processed")
	}
}

// TestMultiShutdownDuringProvisioning verifies shutdown stops admitting
// provisioning globally and preserves every runner.
func TestMultiShutdownDuringProvisioning(t *testing.T) {
	m, fakes := threeRepos(t)
	sessions := map[string]*fakeSession{}
	for _, c := range m.pools {
		sessions[c.ss.ID] = newFakeSession(func(_ context.Context, lastID, _ int) (*scaleset.RunnerScaleSetMessage, error) {
			if lastID > 0 {
				return nil, errScriptDone
			}
			return statsMsg(10), nil
		})
	}
	if err := serveWith(t, m, sessions, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if !m.ShutdownRequested() {
		t.Fatal("shutdown not recorded")
	}
	created := 0
	for _, f := range fakes {
		created += f.createdCount()
		if f.removedCount() != 0 {
			t.Fatalf("drain removed runners: %v", f.removed)
		}
	}
	if created != 4 {
		t.Fatalf("created = %d, want 4", created)
	}
	if err := m.schedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	after := 0
	for _, f := range fakes {
		after += f.createdCount()
	}
	if after != created {
		t.Fatal("provisioning admitted after shutdown")
	}
}

// --- Ownership, recovery and migration -------------------------------------

func TestMultiRecoveryAcrossScaleSets(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(4, 4), testScaleSet("repo-a", 2), testScaleSet("repo-b", 2))
	store := m.store
	started := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	store.ScaleSet("repo-a").Upsert(state.RunnerRecord{Name: "runner-a", ContainerID: cidA, JobID: "j", Phase: state.PhaseRunning, StartedAt: started})
	store.ScaleSet("repo-b").Upsert(state.RunnerRecord{Name: "runner-b1", ContainerID: "cid-b1", Phase: state.PhaseCleaning})
	store.ScaleSet("repo-b").Upsert(state.RunnerRecord{Name: "runner-b2", Phase: state.PhaseProvisioning}) // crash during provisioning
	store.ScaleSet("repo-b").AddPendingDeregistration(runnerGone)
	fakes[0].listResult = []container.Summary{{ID: cidA, State: stateRunning, Labels: labelsFor("repo-a", "runner-a")}}
	fakes[1].listResult = []container.Summary{{ID: "cid-b1", State: stateRunning, Labels: labelsFor("repo-b", "runner-b1")}}
	regA, regB := &fakeRegistry{def: absent}, &fakeRegistry{def: absent}
	m.pools[0].SetRunnerRegistry(regA)
	m.pools[1].SetRunnerRegistry(regB)
	if err := m.recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	a, b := m.pools[0], m.pools[1]
	if r, ok := a.tracker.Get("runner-a"); !ok || r.Phase != reconcile.PhaseRunning || r.JobID != "j" {
		t.Fatalf("repo-a running runner not recovered: %+v", r)
	}
	if _, ok := b.tracker.Get("runner-a"); ok {
		t.Fatal("repo-a's runner adopted by repo-b")
	}
	if r, ok := b.tracker.Get("runner-b1"); !ok || r.Phase != reconcile.PhaseCleaning {
		t.Fatalf("crash during cleanup not resumed: %+v", r)
	}
	// The provisioning record without a container is an unresolved
	// creation: it holds capacity across the restart.
	if r, ok := b.tracker.Get("runner-b2"); !ok || r.Phase != reconcile.PhaseProvisioning || b.tracker.Physical() != 2 {
		t.Fatalf("unresolved provisioning intent not held: %+v physical=%d", r, b.tracker.Physical())
	}
	// Once confirmed absent it is released through repo-b's own registry,
	// and the pending deregistration resumes on the first tick; repo-a's
	// registry was never used for them.
	m.tick(context.Background())
	b.tracker.AgeAmbiguous("runner-b2", ambiguousCreateHold)
	m.tick(context.Background())
	if len(regA.deregs()) != 0 {
		t.Fatalf("repo-a deregistered %v", regA.deregs())
	}
	want := map[string]bool{"runner-b2": true, runnerGone: true}
	for _, n := range regB.deregs() {
		delete(want, n)
	}
	if len(want) != 0 {
		t.Fatalf("repo-b deregistrations = %v, missing %v", regB.deregs(), want)
	}
	if sec, _ := m.store.Section("repo-a"); sec.GitHubURL != "https://github.com/owner/repo-a" {
		t.Fatalf("identity not recorded: %+v", sec.Identity)
	}
}

func TestMultiStartupRefusesRemovedScaleSetWithRunners(t *testing.T) {
	t.Run("state", func(t *testing.T) {
		m, _ := threeRepos(t)
		m.store.ScaleSet("removed").Upsert(state.RunnerRecord{Name: runnerX, ContainerID: cidX, Phase: state.PhaseRunning})
		err := m.recover(context.Background())
		if err == nil || !strings.Contains(err.Error(), `scale set "removed", which is no longer configured`) || !strings.Contains(err.Error(), "max_runners: 0") {
			t.Fatalf("recover = %v, want an actionable refusal", err)
		}
	})
	t.Run("container", func(t *testing.T) {
		m, _ := threeRepos(t)
		m.daemon.(*fakeDaemon).extra = []container.Summary{{ID: cidX, State: stateRunning, Labels: labelsFor("removed", runnerX)}}
		if err := m.recover(context.Background()); err == nil || !strings.Contains(err.Error(), "no longer configured") {
			t.Fatalf("recover = %v", err)
		}
	})
	t.Run("drained scale set is forgotten", func(t *testing.T) {
		m, _ := threeRepos(t)
		m.store.SetIdentity("removed", state.Identity{GitHubURL: "https://github.com/owner/removed", Name: "ci"})
		if err := m.recover(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, ok := m.store.Section("removed"); ok {
			t.Fatal("empty section of a removed scale set not dropped")
		}
	})
	t.Run("runtime orphan holds global capacity", func(t *testing.T) {
		m, _ := threeRepos(t)
		m.daemon.(*fakeDaemon).extra = []container.Summary{{ID: cidX, State: stateRunning, Labels: labelsFor("removed", runnerX)}}
		for _, c := range m.pools {
			demand(c, 5)
		}
		m.tick(context.Background())
		// The quarantined container counts against global capacity (4): the
		// configured scale sets share the remaining 3; it claims none of
		// them, so none of them is blocked.
		if got := physical(m); got[0]+got[1]+got[2] != 3 {
			t.Fatalf("allocation = %v, want 3 (global 4 minus the quarantined container)", got)
		}
		if m.ReadinessDetails()[ReadyScheduler] {
			t.Fatal("scheduler readiness must drop")
		}
	})
}

func TestMultiIdentityChangeNeverTransfersOwnership(t *testing.T) {
	m, _ := threeRepos(t)
	m.store.SetIdentity("repo-a", state.Identity{GitHubURL: "https://github.com/owner/elsewhere", Name: "docker-ci", RemoteID: 7})
	m.store.ScaleSet("repo-a").Upsert(state.RunnerRecord{Name: "runner-a", ContainerID: cidA, Phase: state.PhaseRunning})
	if err := m.recover(context.Background()); err == nil || !strings.Contains(err.Error(), "never transfers ownership") {
		t.Fatalf("recover = %v, want refusal", err)
	}

	m, fakes := threeRepos(t)
	labels := labelsFor("repo-a", "runner-a")
	labels["io.github-runner-autoscaler.github-url"] = "https://github.com/owner/elsewhere"
	labels[docker.LabelScaleSet], labels[docker.LabelScaleSetName] = "7", testScaleSetName
	// Production ownership rules: the scope label conflicts.
	fakes[0].strict = &docker.Owner{LocalID: "repo-a", GitHubURL: m.pools[0].ss.Scope.Key(), Name: testScaleSetName}
	m.daemon.(*fakeDaemon).extra = []container.Summary{{ID: cidA, State: stateRunning, Labels: labels}}
	if err := m.recover(context.Background()); err == nil || !strings.Contains(err.Error(), "never transfers ownership") {
		t.Fatalf("recover = %v, want refusal for a re-identified container", err)
	}
}

func TestMultiResolveRefusesReplacedRemoteScaleSet(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(2, 2), testScaleSet("repo-a", 2))
	c := m.pools[0]
	c.scaleSetID = 0
	m.store.SetIdentity("repo-a", state.Identity{GitHubURL: c.ss.Scope.Key(), Name: c.ss.Name, RemoteID: 7})
	if err := c.tracker.Recover("runner-a", cidA, reconcile.PhaseRunning, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := c.resolve(context.Background(), &scaleset.RunnerScaleSet{ID: 8, Name: testScaleSetName}); err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("resolve = %v, want refusal", err)
	}
	if c.ScaleSetID() != 0 {
		t.Fatal("refused resolution recorded")
	}
	// A legacy container labelled for another remote scale set is refused
	// as well.
	c.tracker.Remove("runner-a")
	labels := labelsFor("repo-a", "runner-l")
	labels["io.github-runner-autoscaler.scale-set-id"] = "3"
	fakes[0].listResult = []container.Summary{{ID: "cid-l", State: stateRunning, Labels: labels}}
	if err := c.resolve(context.Background(), &scaleset.RunnerScaleSet{ID: 8, Name: testScaleSetName}); err == nil || !strings.Contains(err.Error(), `labelled for remote scale set "3"`) {
		t.Fatalf("resolve = %v", err)
	}
	fakes[0].listResult = nil
	if err := c.resolve(context.Background(), &scaleset.RunnerScaleSet{ID: 8, Name: testScaleSetName}); err != nil {
		t.Fatal(err)
	}
	if sec, _ := m.store.Section("repo-a"); sec.RemoteID != 8 || c.ScaleSetID() != 8 {
		t.Fatalf("resolution not recorded: %+v", sec.Identity)
	}
}

func TestMultiLegacyMigration(t *testing.T) {
	writeV1 := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		st, err := state.Open(dir, testInstance)
		if err != nil {
			t.Fatal(err)
		}
		_ = st
		raw := `{"instance_id":"` + testInstance + `","runners":[{"name":"runner-old","container_id":"cid-old","job_id":"j1","phase":"running","started_at":"2026-12-01T00:00:00Z"}],"pending_deregistrations":["runner-gone"]}`
		if err := writeFile(dir+"/state.json", raw); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	t.Run("legacy environment mode adopts automatically", func(t *testing.T) {
		dir := writeV1(t)
		c, fake := testController(t)
		store, err := state.Open(dir, testInstance)
		if err != nil {
			t.Fatal(err)
		}
		useStore(c, store)
		fake.listResult = []container.Summary{{ID: cidOld, State: stateRunning, Labels: managedLabels("runner-old")}}
		reg := &fakeRegistry{def: absent}
		c.SetRunnerRegistry(reg)
		if err := c.mgr.recover(context.Background()); err != nil {
			t.Fatal(err)
		}
		if r, ok := c.tracker.Get("runner-old"); !ok || r.Phase != reconcile.PhaseRunning || r.JobID != "j1" {
			t.Fatalf("active 1.x runner not preserved: %+v", r)
		}
		c.mgr.tick(context.Background())
		if len(reg.deregs()) != 1 || reg.deregs()[0] != runnerGone {
			t.Fatalf("pending 1.x deregistration not resumed: %v", reg.deregs())
		}
		reloaded, _ := state.Open(dir, testInstance)
		if _, legacy := reloaded.Legacy(); legacy {
			t.Fatal("legacy section left after adoption")
		}
		if got := reloaded.ScaleSet(config.LegacyScaleSetID).Runners(); len(got) != 1 {
			t.Fatalf("migrated state = %v", got)
		}
	})

	t.Run("file mode without adopter fails closed", func(t *testing.T) {
		dir := writeV1(t)
		m, _ := threeRepos(t)
		store, err := state.Open(dir, testInstance)
		if err != nil {
			t.Fatal(err)
		}
		m.store = store
		for _, c := range m.pools {
			c.store = store.ScaleSet(c.ss.ID)
		}
		err = m.recover(context.Background())
		if err == nil || !strings.Contains(err.Error(), "adopt_legacy_runners") {
			t.Fatalf("recover = %v, want refusal naming adopt_legacy_runners", err)
		}
		reloaded, _ := state.Open(dir, testInstance)
		if l, ok := reloaded.Legacy(); !ok || len(l.Runners) != 1 {
			t.Fatal("legacy state must be kept untouched when startup is refused")
		}
	})

	t.Run("legacy container without adopter fails closed", func(t *testing.T) {
		m, _ := threeRepos(t)
		m.daemon.(*fakeDaemon).extra = []container.Summary{{ID: cidOld, State: stateRunning, Labels: managedLabels("runner-old")}}
		if err := m.recover(context.Background()); err == nil || !strings.Contains(err.Error(), "single-scale-set (1.x)") {
			t.Fatalf("recover = %v", err)
		}
	})
}

func TestMultiCrossScaleSetDeregistrationUsesOwnClient(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(4, 4), testScaleSet("repo-a", 2), testScaleSet("repo-b", 2))
	ctx := context.Background()
	a, b := m.pools[0], m.pools[1]
	a.scaleSetID, b.scaleSetID = 7, 7 // numeric collision across scopes
	regA := &fakeRegistry{def: offline}
	regB := &fakeRegistry{def: offline, notOwned: true}
	a.SetRunnerRegistry(regA)
	b.SetRunnerRegistry(regB)
	name, id := provisionOne(t, a, fakes[0])
	fakes[0].listResult = []container.Summary{{ID: id, State: testStateExited, Labels: labelsFor("repo-a", name)}}
	if err := reconcileFromDocker(a, ctx); err != nil {
		t.Fatal(err)
	}
	if got := regA.deregs(); len(got) != 1 || got[0] != name {
		t.Fatalf("repo-a deregistered %v", got)
	}
	if regB.deregCalls != 0 {
		t.Fatal("repo-b's client used for repo-a's runner")
	}
	_ = gh.ErrRunnerNotOwned
}

// resolverFunc adapts a function to scaleSetResolver.
type resolverFunc func(context.Context) (*scaleset.RunnerScaleSet, error)

func (f resolverFunc) EnsureScaleSet(ctx context.Context) (*scaleset.RunnerScaleSet, error) {
	return f(ctx)
}

func writeFile(path, data string) error { return os.WriteFile(path, []byte(data), 0o600) }
