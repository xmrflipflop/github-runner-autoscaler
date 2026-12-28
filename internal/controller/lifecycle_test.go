package controller

import (
	"context"
	"errors"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/docker/docker/api/types/container"
	gh "github.com/xmrflipflop/github-runner-autoscaler/internal/github"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/reconcile"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/state"
)

// TestRecoveredUnknownContainersHoldCapacity is the regression test for the
// capacity accounting defect: two running containers recovered in the
// unknown phase with MAX_RUNNERS=2 already fill the physical limit, so
// reconciliation plus scaling must not create any additional runner. The
// previous Active()-based accounting excluded unknown runners and created
// two more containers (four physical runners against a limit of two).
func TestRecoveredUnknownContainersHoldCapacity(t *testing.T) {
	c, fake := testController(t)
	setMaxRunners(c, 2)
	c.tracker = reconcile.NewTracker(reconcile.CapacityPolicy{MaxRunners: 2}, c.cfg.RunnerResourceLimitMode)
	// Started long ago (beyond the idle timeout): their state is ambiguous.
	fake.startedAt = time.Now().Add(-time.Hour)
	fake.listResult = []container.Summary{
		{ID: "cid-u1", State: stateRunning, Labels: managedLabels("runner-u1")},
		{ID: "cid-u2", State: stateRunning, Labels: managedLabels("runner-u2")},
	}

	ctx := context.Background()
	if err := recoverFromDocker(c, ctx); err != nil {
		t.Fatal(err)
	}
	if err := reconcileFromDocker(c, ctx); err != nil {
		t.Fatal(err)
	}
	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 5},
	}
	if err := c.handleMessage(ctx, msg); err != nil {
		t.Fatal(err)
	}
	c.mgr.tick(ctx)

	if n := fake.createdCount(); n != 0 {
		t.Fatalf("MAX_RUNNERS=2 is already filled by two unknown containers, but %d runners were created", n)
	}
	if got := c.tracker.Physical(); got != 2 {
		t.Fatalf("physical = %d, want 2", got)
	}
}

// TestReconcileNeverResolvesUnknownFromStartTime verifies that a recent
// container start time is not treated as evidence that an unknown runner is
// idle. The previous implementation converted such runners to idle, after
// which idle-timeout or scale-down could remove a runner executing a job.
func TestReconcileNeverResolvesUnknownFromStartTime(t *testing.T) {
	c, fake := testController(t)
	// No authoritative status source: only container data is available,
	// which must never resolve an unknown runner.
	c.SetRunnerRegistry(nil)
	fake.startedAt = time.Now() // well within the idle timeout
	fake.listResult = []container.Summary{
		{ID: "cid-u", State: stateRunning, Labels: managedLabels("runner-u")},
	}
	ctx := context.Background()
	if err := recoverFromDocker(c, ctx); err != nil {
		t.Fatal(err)
	}
	if err := reconcileFromDocker(c, ctx); err != nil {
		t.Fatal(err)
	}
	r, _ := c.tracker.Get("runner-u")
	if r.Phase != reconcile.PhaseUnknown {
		t.Fatalf("phase = %s, want unknown: container age is not authoritative", r.Phase)
	}

	// Demand drops to zero: an unknown runner must not be retired.
	if err := c.handleMessage(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 0},
	}); err != nil {
		t.Fatal(err)
	}
	if fake.removedCount() != 0 {
		t.Fatalf("unknown runner removed: %v", fake.removed)
	}

	// An authoritative job event resolves it.
	if err := c.handleMessage(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:          2,
		JobStartedMessages: []*scaleset.JobStarted{{RunnerName: "runner-u", JobID: testJobID}},
	}); err != nil {
		t.Fatal(err)
	}
	if r, _ := c.tracker.Get("runner-u"); r.Phase != reconcile.PhaseRunning || r.JobID != testJobID {
		t.Fatalf("job started must resolve unknown to running, got %+v", r)
	}
}

// TestStartFailureRetainsContainerID verifies that a container created but
// not started is tracked by ID, holds capacity until its removal is
// confirmed, and is retried by reconciliation when removal fails. The
// previous implementation discarded the ID and released capacity
// immediately, leaking the container when the provisioner's best-effort
// cleanup failed.
func TestStartFailureRetainsContainerID(t *testing.T) {
	c, fake := testController(t)
	fake.live = true
	fake.createErr = errors.New("start failed")
	fake.startFails = true
	fake.removeErr = errors.New("daemon busy")

	ctx := context.Background()
	if err := c.handleMessage(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}); err != nil {
		t.Fatal(err)
	}

	all := c.tracker.All()
	if len(all) != 1 {
		t.Fatalf("expected one tracked record, got %d", len(all))
	}
	var name string
	var r reconcile.Runner
	for name, r = range all {
	}
	if r.ContainerID == "" {
		t.Fatal("container ID of the created-but-unstarted container was discarded")
	}
	if r.Phase != reconcile.PhaseCleaning {
		t.Fatalf("phase = %s, want cleaning", r.Phase)
	}
	if c.tracker.Physical() != 1 {
		t.Fatalf("capacity released before removal was confirmed, physical = %d", c.tracker.Physical())
	}
	if recs := c.store.Runners(); len(recs) != 1 || recs[0].ContainerID != r.ContainerID || recs[0].Phase != "cleaning" {
		t.Fatalf("cleaning record with container ID must be persisted, got %+v", recs)
	}

	// Removal keeps failing: reconciliation retries on its bounded schedule
	// and the record stays.
	c.cleanupRetry[name] = retryState{attempts: 1, next: time.Time{}}
	c.mgr.tick(ctx)
	if _, ok := c.tracker.Get(name); !ok {
		t.Fatal("record dropped although removal was never confirmed")
	}

	// Removal succeeds on the next due retry: capacity is released.
	fake.mu.Lock()
	fake.removeErr = nil
	fake.mu.Unlock()
	c.cleanupRetry[name] = retryState{attempts: 2, next: time.Time{}}
	c.retryCleanup(ctx)
	if _, ok := c.tracker.Get(name); ok {
		t.Fatal("record must be released after confirmed removal")
	}
	if c.tracker.Physical() != 0 {
		t.Fatalf("physical = %d after confirmed removal", c.tracker.Physical())
	}
}

// TestAmbiguousCreateRecoveredThroughLabels verifies that a creation whose
// Docker response was lost (error, no ID) is resolved on the next
// reconciliation by finding the container through its runner-name label.
// The capacity is held throughout, so MAX_RUNNERS cannot be exceeded while
// the outcome is unknown.
func TestAmbiguousCreateRecoveredThroughLabels(t *testing.T) {
	const ambiguousID = "cid-ambiguous"
	c, fake := testController(t)
	setMaxRunners(c, 1)
	c.tracker = reconcile.NewTracker(reconcile.CapacityPolicy{MaxRunners: 1}, c.cfg.RunnerResourceLimitMode)
	fake.createErr = errors.New("context deadline exceeded")

	ctx := context.Background()
	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}
	if err := c.handleMessage(ctx, msg); err != nil {
		t.Fatal(err)
	}
	var name string
	for name = range c.tracker.All() {
	}

	// The daemon did create the container; the response was lost.
	fake.mu.Lock()
	fake.createErr = nil
	fake.listResult = []container.Summary{
		{ID: ambiguousID, State: stateRunning, Labels: managedLabels(name)},
	}
	fake.mu.Unlock()
	c.mu.Lock()
	c.provisionFailures = 0
	c.mu.Unlock()

	// A scale pass before reconciliation must not exceed the limit.
	if err := c.handleMessage(ctx, msg); err != nil {
		t.Fatal(err)
	}
	if n := fake.createdCount(); n != 0 {
		t.Fatalf("ambiguous creation must hold capacity; %d additional runners created", n)
	}

	if err := reconcileFromDocker(c, ctx); err != nil {
		t.Fatal(err)
	}
	r, ok := c.tracker.Get(name)
	if !ok || r.ContainerID != ambiguousID || r.Phase != reconcile.PhaseUnknown {
		t.Fatalf("ambiguous creation not adopted through its label: %+v (tracked=%v)", r, ok)
	}
	if recs := c.store.Runners(); len(recs) != 1 || recs[0].ContainerID != ambiguousID {
		t.Fatalf("adopted container must be persisted, got %+v", recs)
	}
}

// TestTickRetriesProvisioningWithoutNewMessages verifies that capacity is
// reconciled from the last authoritative statistics on every tick, so a
// failed provisioning attempt is retried even when GitHub sends no further
// messages.
func TestTickRetriesProvisioningWithoutNewMessages(t *testing.T) {
	c, fake := testController(t)
	ctx := context.Background()

	// JIT generation fails once: no container can exist.
	c.SetJITProvider(&flakyJIT{failures: 1})
	if err := c.handleMessage(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if fake.createdCount() != 0 || c.tracker.Physical() != 0 {
		t.Fatalf("expected no runner after JIT failure, created=%d physical=%d", fake.createdCount(), c.tracker.Physical())
	}

	// The backoff window passes; no new GitHub message arrives.
	c.mu.Lock()
	c.lastProvisionFailure = time.Now().Add(-time.Hour)
	c.mu.Unlock()
	c.mgr.tick(ctx)
	if fake.createdCount() != 1 {
		t.Fatalf("tick must retry provisioning from the last statistics, created = %d", fake.createdCount())
	}
}

type flakyJIT struct {
	mu       sync.Mutex
	failures int
}

func (f *flakyJIT) GenerateJITConfig(_ context.Context, _ int, name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failures > 0 {
		f.failures--
		return "", errors.New("github unavailable")
	}
	return "jit-config-for-" + name, nil
}

// TestTickRetriesCleanupOfRunningContainer verifies that a runner already
// selected for cleanup is removed by reconciliation even though its
// container is still running. The previous loop skipped every running
// container, so such a runner was never retried.
func TestTickRetriesCleanupOfRunningContainer(t *testing.T) {
	c, fake := testController(t)
	fake.listResult = []container.Summary{
		{ID: "cid-c", State: stateRunning, Labels: managedLabels("runner-c")},
	}
	if err := c.tracker.Recover("runner-c", "cid-c", reconcile.PhaseCleaning, time.Now()); err != nil {
		t.Fatal(err)
	}
	c.mgr.tick(context.Background())
	if fake.removedCount() != 1 {
		t.Fatalf("running container in cleaning must be removed, removed = %v", fake.removed)
	}
	if _, ok := c.tracker.Get("runner-c"); ok {
		t.Fatal("record must be released after confirmed removal")
	}
}

// TestDrainRetainsUnconfirmedCleanup verifies that drain never drops a
// record whose container removal failed: it stays persisted so the next
// start resumes the cleanup. The previous drain dropped it unconditionally.
func TestDrainRetainsUnconfirmedCleanup(t *testing.T) {
	c, fake := testController(t)
	fake.removeErr = errors.New("daemon busy")
	if err := c.tracker.Recover("runner-c", "cid-c", reconcile.PhaseCleaning, time.Now()); err != nil {
		t.Fatal(err)
	}
	c.persist("runner-c")
	c.drain(context.Background())
	if _, ok := c.tracker.Get("runner-c"); !ok {
		t.Fatal("unconfirmed cleanup dropped during drain")
	}
	if recs := c.store.Runners(); len(recs) != 1 || recs[0].Phase != "cleaning" {
		t.Fatalf("unconfirmed cleanup must stay persisted, got %+v", recs)
	}
}

// TestServeSerialisesConcurrentWork drives the real production goroutines
// (serve, the event loop with fast reconciliation ticks, the session
// supervisor and the real upstream listener over a scripted session) while
// the environment changes underneath: containers crash, jobs start and
// complete and demand fluctuates. Run under -race it proves no tracker state
// is shared unsafely, and it asserts MAX_RUNNERS is never exceeded by
// physically existing containers.
func TestServeSerialisesConcurrentWork(t *testing.T) {
	c, fake := testController(t)
	fake.live = true
	c.mgr.reconcileInterval = time.Millisecond

	var crashes atomic.Int32
	rng := rand.New(rand.NewSource(1)) //nolint:gosec // deterministic test data
	i := 0
	session := newFakeSession(func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
		if i >= 300 {
			return nil, errScriptDone
		}
		msg := &scaleset.RunnerScaleSetMessage{
			MessageID:  i,
			Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: rng.Intn(6)},
		}
		i++
		fake.mu.Lock()
		for name, id := range fake.created {
			if _, alive := fake.containers[id]; !alive {
				continue
			}
			switch rng.Intn(4) {
			case 0:
				msg.JobStartedMessages = append(msg.JobStartedMessages, &scaleset.JobStarted{RunnerName: name, JobMessageBase: scaleset.JobMessageBase{JobID: "job-" + name}})
			case 1:
				msg.JobCompletedMessages = append(msg.JobCompletedMessages, &scaleset.JobCompleted{RunnerName: name, JobMessageBase: scaleset.JobMessageBase{JobID: "job-" + name}})
			}
		}
		fake.mu.Unlock()
		time.Sleep(100 * time.Microsecond)
		return msg, nil
	})

	// Environment chaos: containers crash behind the controller's back while
	// health-style readers poll the controller concurrently.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		rng := rand.New(rand.NewSource(2)) //nolint:gosec // deterministic test data
		for {
			select {
			case <-stop:
				return
			default:
			}
			fake.mu.Lock()
			var ids []string
			for id := range fake.containers {
				ids = append(ids, id)
			}
			fake.mu.Unlock()
			if len(ids) > 0 && rng.Intn(3) == 0 {
				fake.setState(ids[rng.Intn(len(ids))], "exited")
				crashes.Add(1)
			}
			_ = c.LastReconciliation()
			_ = c.mgr.Ready()
			_ = c.mgr.ReadinessDetails()
			_ = c.mgr.ScaleSetHealth()
			time.Sleep(200 * time.Microsecond)
		}
	}()

	err := serveWith(t, c.mgr, map[string]*fakeSession{c.ss.ID: session}, 30*time.Second)
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatalf("serve: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.maxLive > c.ss.MaxRunners {
		t.Fatalf("MAX_RUNNERS=%d exceeded: %d containers existed at once", c.ss.MaxRunners, fake.maxLive)
	}
	if len(fake.created) == 0 || crashes.Load() == 0 {
		t.Fatalf("test exercised nothing: created=%d crashes=%d", len(fake.created), crashes.Load())
	}
	if !session.closed {
		t.Fatal("message session not closed on shutdown")
	}
}

// TestServeJoinsEventLoopBeforeDrain verifies the reconciliation loop is
// provably stopped before shutdown work begins: no reconciliation pass
// (ListManaged) may run once drain has started removing runners.
func TestServeJoinsEventLoopBeforeDrain(t *testing.T) {
	c, fake := testController(t)
	c.mgr.reconcileInterval = time.Millisecond
	fake.removeDelay = 20 * time.Millisecond
	fake.listResult = []container.Summary{
		{ID: "cid-c", State: stateRunning, Labels: managedLabels("runner-c")},
	}
	if err := c.tracker.Recover("runner-c", "cid-c", reconcile.PhaseCleaning, time.Now()); err != nil {
		t.Fatal(err)
	}
	// Keep reconciliation from completing the cleanup before shutdown so
	// drain performs it.
	c.cleanupRetry["runner-c"] = retryState{attempts: 1, next: time.Now().Add(time.Hour)}

	session := newFakeSession(func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
		time.Sleep(15 * time.Millisecond) // let several ticks run
		return nil, errScriptDone
	})
	if err := serveWith(t, c.mgr, map[string]*fakeSession{c.ss.ID: session}, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)

	fake.mu.Lock()
	events := append([]string(nil), fake.events...)
	fake.mu.Unlock()
	firstRemove := -1
	lists := 0
	for i, e := range events {
		if e == "remove" && firstRemove < 0 {
			firstRemove = i
		}
		if e == "list" {
			lists++
			if firstRemove >= 0 {
				t.Fatalf("reconciliation ran after drain started: events %v", events)
			}
		}
	}
	if firstRemove < 0 || lists == 0 {
		t.Fatalf("test exercised nothing: events %v", events)
	}
	if _, ok := c.tracker.Get("runner-c"); ok {
		t.Fatal("drain must complete the pending cleanup")
	}
}

// TestScaleAfterLoopStoppedFailsFast verifies Scale never blocks forever
// once the event loop has exited.
func TestScaleAfterLoopStoppedFailsFast(t *testing.T) {
	c, _ := testController(t)
	session := newFakeSession(func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
		return nil, errScriptDone
	})
	if err := serveWith(t, c.mgr, map[string]*fakeSession{c.ss.ID: session}, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := c.Scale(context.Background(), nil); !errors.Is(err, errLoopStopped) {
		t.Fatalf("Scale after shutdown = %v, want errLoopStopped", err)
	}
}

// --- Registration readiness (identity existence is not readiness) ---------

// provisionOne provisions a single runner for one assigned job and returns
// its name and container ID.
func provisionOne(t *testing.T, c *Controller, fake *fakeProvisioner) (string, string) {
	t.Helper()
	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	for name, id := range fake.created {
		return name, id
	}
	t.Fatal("no runner provisioned")
	return "", ""
}

// observeNow runs a reconciliation pass that reports the given containers
// as running, with the per-runner status throttle cleared.
func observeNow(t *testing.T, c *Controller, fake *fakeProvisioner, running map[string]string) {
	t.Helper()
	c.statusChecks = map[string]time.Time{}
	fake.listResult = nil
	for name, id := range running {
		fake.listResult = append(fake.listResult, container.Summary{ID: id, State: stateRunning, Labels: managedLabels(name)})
	}
	if err := reconcileFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
}

// TestOfflineIdentityIsNotReadiness is the regression test for treating a
// runner identity's existence as registration: GenerateJitRunnerConfig
// creates the identity (offline) before the runner connects, so an
// existing-but-offline runner must stay unconfirmed provisioning, holding
// capacity, and never become schedulable idle.
func TestOfflineIdentityIsNotReadiness(t *testing.T) {
	c, fake := testController(t)
	c.SetRunnerRegistry(&fakeRegistry{def: offline})
	name, id := provisionOne(t, c, fake)

	for range 3 {
		observeNow(t, c, fake, map[string]string{name: id})
	}
	r, _ := c.tracker.Get(name)
	if r.Phase != reconcile.PhaseProvisioning || r.Registered {
		t.Fatalf("offline identity = (phase %s, registered %t), want (provisioning, false)", r.Phase, r.Registered)
	}
	if c.tracker.IdleCount() != 0 {
		t.Fatal("an offline runner must never count as idle capacity")
	}
	if c.tracker.Physical() != 1 {
		t.Fatalf("physical = %d, want 1 (unconfirmed runners hold capacity)", c.tracker.Physical())
	}
	if r.NotReadySince.IsZero() {
		t.Fatal("an authoritative offline observation must start the not-ready window")
	}
}

// TestOnlineRunnerBecomesIdle verifies the authoritative path to idle.
func TestOnlineRunnerBecomesIdle(t *testing.T) {
	c, fake := testController(t)
	reg := &fakeRegistry{def: offline}
	c.SetRunnerRegistry(reg)
	name, id := provisionOne(t, c, fake)

	reg.set(name, onlineIdle)
	observeNow(t, c, fake, map[string]string{name: id})
	r, _ := c.tracker.Get(name)
	if r.Phase != reconcile.PhaseIdle || !r.Registered || !r.NotReadySince.IsZero() {
		t.Fatalf("online runner = (phase %s, registered %t, notReadySince %v), want (idle, true, zero)", r.Phase, r.Registered, r.NotReadySince)
	}
}

// TestBusyRunnerTrackedAsRunning verifies that a runner GitHub reports busy
// is tracked as running (never idle), so scale-down and timers cannot
// remove it while it executes a job.
func TestBusyRunnerTrackedAsRunning(t *testing.T) {
	c, fake := testController(t)
	reg := &fakeRegistry{def: offline}
	c.SetRunnerRegistry(reg)
	name, id := provisionOne(t, c, fake)

	reg.set(name, onlineBusy)
	observeNow(t, c, fake, map[string]string{name: id})
	r, _ := c.tracker.Get(name)
	if r.Phase != reconcile.PhaseRunning {
		t.Fatalf("busy runner phase = %s, want running", r.Phase)
	}
	if err := c.scaleTo(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	c.tracker.AgeStart(name, 24*time.Hour)
	c.tracker.AgeCreated(name, 24*time.Hour)
	c.reapExpired(context.Background())
	if len(fake.removed) != 0 {
		t.Fatalf("a busy runner must never be removed by scale-down or timers: %v", fake.removed)
	}
}

// TestNotConnectedRunnerRemovedAndDeregistered verifies failed registration
// cleanup: a runner GitHub reports not connected beyond the registration
// timeout is removed and its identity deregistered; before the timeout it
// is kept.
func TestNotConnectedRunnerRemovedAndDeregistered(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status gh.RunnerStatus
	}{
		{"identity offline (container cannot connect)", offline},
		{"identity absent (expired or removed JIT identity)", absent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, fake := testController(t)
			reg := &fakeRegistry{def: tc.status}
			c.SetRunnerRegistry(reg)
			name, id := provisionOne(t, c, fake)
			observeNow(t, c, fake, map[string]string{name: id})

			c.reapExpired(context.Background())
			if len(fake.removed) != 0 {
				t.Fatalf("removed before the registration timeout: %v", fake.removed)
			}
			c.tracker.AgeNotReady(name, c.ss.RegistrationTimeout+time.Minute)
			c.reapExpired(context.Background())
			if len(fake.removed) != 1 || fake.removed[0] != id {
				t.Fatalf("removed = %v, want [%s]", fake.removed, id)
			}
			if _, ok := c.tracker.Get(name); ok {
				t.Fatal("record must be released after confirmed removal")
			}
			if got := reg.deregs(); len(got) != 1 || got[0] != name {
				t.Fatalf("deregistered = %v, want [%s]", got, name)
			}
		})
	}
}

// TestLookupFailureNeverRemoves verifies the conservative fallback: while
// GitHub status lookups fail, nothing is inferred and nothing is removed,
// however old the last not-ready observation is. A failed lookup restarts
// the not-ready window, so once lookups recover the runner is not removed
// on the strength of the observation made before the outage.
func TestLookupFailureNeverRemoves(t *testing.T) {
	c, fake := testController(t)
	reg := &fakeRegistry{def: offline}
	c.SetRunnerRegistry(reg)
	name, id := provisionOne(t, c, fake)
	c.tracker.AgeNotReady(name, c.ss.RegistrationTimeout+time.Minute)

	reg.mu.Lock()
	reg.err = errors.New("github api unavailable")
	reg.mu.Unlock()
	observeNow(t, c, fake, map[string]string{name: id})
	c.tracker.AgeStart(name, 24*time.Hour)
	c.reapExpired(context.Background())
	if len(fake.removed) != 0 {
		t.Fatalf("a runner must not be removed while status lookups fail: %v", fake.removed)
	}
	r, _ := c.tracker.Get(name)
	if r.Phase != reconcile.PhaseProvisioning {
		t.Fatalf("phase = %s, want provisioning (nothing inferred from a failed lookup)", r.Phase)
	}
	if !r.NotReadySince.IsZero() {
		t.Fatal("a failed lookup must reset the not-ready window")
	}

	// Lookups recover and report offline: a NEW window starts; the runner
	// is kept until that window exceeds the timeout.
	reg.mu.Lock()
	reg.err = nil
	reg.mu.Unlock()
	observeNow(t, c, fake, map[string]string{name: id})
	c.reapExpired(context.Background())
	if len(fake.removed) != 0 {
		t.Fatalf("removed = %v: the pre-outage observation must not count after a failed lookup", fake.removed)
	}
}

// TestAPIOutageLongerThanRegistrationTimeout is the regression test for
// the not-ready window surviving a GitHub API outage: a runner observed
// offline, followed by an outage longer than RUNNER_REGISTRATION_TIMEOUT,
// must not be removed when lookups recover. Removal requires a fresh,
// continuous authoritative offline window, re-confirmed immediately before
// the removal.
func TestAPIOutageLongerThanRegistrationTimeout(t *testing.T) {
	c, fake := testController(t)
	reg := &fakeRegistry{def: offline}
	c.SetRunnerRegistry(reg)
	ctx := context.Background()
	name, id := provisionOne(t, c, fake) // first lookup: offline, window starts
	timeout := c.ss.RegistrationTimeout

	// The API goes down; reconciliation keeps trying during the outage.
	reg.mu.Lock()
	reg.err = errors.New("503 service unavailable")
	reg.mu.Unlock()
	for range 3 {
		observeNow(t, c, fake, map[string]string{name: id})
		c.retireChecks = map[string]time.Time{}
		c.reapExpired(ctx)
	}
	// The outage lasted longer than the registration timeout (the earliest
	// observation is now far in the past).
	c.tracker.AgeNotReady(name, 2*timeout)
	c.tracker.AgeCreated(name, 2*timeout)
	c.reapExpired(ctx)
	if len(fake.removed) != 0 {
		t.Fatalf("removed during the outage: %v", fake.removed)
	}

	// The API recovers: the first successful lookup starts a new window.
	reg.mu.Lock()
	reg.err = nil
	reg.mu.Unlock()
	observeNow(t, c, fake, map[string]string{name: id})
	c.retireChecks = map[string]time.Time{}
	c.reapExpired(ctx)
	if len(fake.removed) != 0 || len(reg.deregs()) != 0 {
		t.Fatalf("removed=%v deregistered=%v right after the outage; API unavailability is not proof of inactivity",
			fake.removed, reg.deregs())
	}
	r, _ := c.tracker.Get(name)
	if r.NotReadySince.IsZero() || time.Since(r.NotReadySince) > time.Minute {
		t.Fatalf("a new not-ready window must start at the first post-outage observation, got %v", r.NotReadySince)
	}

	// Lookups fail again just as the new window would expire: the fresh
	// pre-removal lookup fails, so the runner is preserved and the window
	// restarts.
	c.tracker.AgeNotReady(name, timeout+time.Minute)
	reg.mu.Lock()
	reg.err = errors.New("503 service unavailable")
	reg.mu.Unlock()
	c.retireChecks = map[string]time.Time{}
	c.reapExpired(ctx)
	if len(fake.removed) != 0 {
		t.Fatalf("removed although the fresh pre-removal lookup failed: %v", fake.removed)
	}
	if r, _ := c.tracker.Get(name); !r.NotReadySince.IsZero() {
		t.Fatal("the failed pre-removal lookup must restart the window")
	}

	// A full window of fresh offline observations: removed and deregistered.
	reg.mu.Lock()
	reg.err = nil
	reg.mu.Unlock()
	observeNow(t, c, fake, map[string]string{name: id})
	c.tracker.AgeNotReady(name, timeout+time.Minute)
	c.retireChecks = map[string]time.Time{}
	c.reapExpired(ctx)
	if len(fake.removed) != 1 || fake.removed[0] != id {
		t.Fatalf("removed = %v, want [%s] after a fresh continuous offline window", fake.removed, id)
	}
	if got := reg.deregs(); len(got) != 1 || got[0] != name {
		t.Fatalf("deregistered = %v, want [%s] exactly once", got, name)
	}
}

// TestNotReadyRemovalRequiresFreshObservation verifies that the not-ready
// reaper re-checks GitHub immediately before removal: a runner that came
// online (or became busy) since the last throttled observation is resolved,
// not removed.
func TestNotReadyRemovalRequiresFreshObservation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		now   gh.RunnerStatus
		phase reconcile.Phase
	}{
		{"now online and idle", onlineIdle, reconcile.PhaseIdle},
		{"now busy", onlineBusy, reconcile.PhaseRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, fake := testController(t)
			reg := &fakeRegistry{def: offline}
			c.SetRunnerRegistry(reg)
			name, _ := provisionOne(t, c, fake)
			c.tracker.AgeNotReady(name, c.ss.RegistrationTimeout+time.Minute)
			reg.set(name, tc.now)
			c.reapExpired(context.Background())
			if len(fake.removed) != 0 || len(reg.deregs()) != 0 {
				t.Fatalf("removed=%v deregistered=%v; the fresh observation shows the runner connected",
					fake.removed, reg.deregs())
			}
			if r, _ := c.tracker.Get(name); r.Phase != tc.phase {
				t.Fatalf("phase = %s, want %s", r.Phase, tc.phase)
			}
		})
	}
}

// TestJobStartedConfirmsRegistration verifies that a job event is
// authoritative registration evidence even while GitHub's status lookup
// still reports the runner offline.
func TestJobStartedConfirmsRegistration(t *testing.T) {
	c, fake := testController(t)
	c.SetRunnerRegistry(&fakeRegistry{def: offline})
	name, _ := provisionOne(t, c, fake)

	startMsg := &scaleset.RunnerScaleSetMessage{
		MessageID:          2,
		JobStartedMessages: []*scaleset.JobStarted{{RunnerName: name, JobID: testJobID}},
	}
	if err := c.handleMessage(context.Background(), startMsg); err != nil {
		t.Fatal(err)
	}
	r, _ := c.tracker.Get(name)
	if !r.Registered || r.Phase != reconcile.PhaseRunning {
		t.Fatalf("runner = (registered %t, phase %s), want (true, running)", r.Registered, r.Phase)
	}
	c.tracker.AgeNotReady(name, 24*time.Hour)
	c.tracker.AgeStart(name, 24*time.Hour)
	c.tracker.AgeCreated(name, 24*time.Hour)
	c.reapExpired(context.Background())
	if _, ok := c.tracker.Get(name); !ok {
		t.Fatal("a running runner must survive the not-ready reaper")
	}
}

// --- Abandoned identity cleanup -------------------------------------------

// TestJobCompletionDoesNotDeregister verifies that a runner removed after
// its job completed is not deregistered by the controller: the ephemeral
// runner deregisters itself.
func TestJobCompletionDoesNotDeregister(t *testing.T) {
	c, fake := testController(t)
	reg := &fakeRegistry{def: onlineIdle}
	c.SetRunnerRegistry(reg)
	name, _ := provisionOne(t, c, fake)
	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:            2,
		JobStartedMessages:   []*scaleset.JobStarted{{RunnerName: name, JobID: testJobID}},
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: name, JobID: testJobID, Result: "succeeded"}},
	}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if len(fake.removed) != 1 {
		t.Fatalf("removed = %v, want the completed runner", fake.removed)
	}
	if got := reg.deregs(); len(got) != 0 {
		t.Fatalf("completed runner must not be deregistered by the controller, got %v", got)
	}
}

// TestUnexpectedTerminationDeregisters verifies that a runner whose
// container exited without any job event is removed and its identity
// deregistered.
func TestUnexpectedTerminationDeregisters(t *testing.T) {
	c, fake := testController(t)
	reg := &fakeRegistry{def: onlineIdle}
	c.SetRunnerRegistry(reg)
	name, id := provisionOne(t, c, fake)
	if r, _ := c.tracker.Get(name); r.Phase != reconcile.PhaseIdle {
		t.Fatalf("phase = %s, want idle", r.Phase)
	}
	fake.listResult = []container.Summary{{ID: id, State: "exited", Labels: managedLabels(name)}}
	if err := reconcileFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fake.removed) != 1 {
		t.Fatalf("removed = %v, want the exited runner", fake.removed)
	}
	if got := reg.deregs(); len(got) != 1 || got[0] != name {
		t.Fatalf("deregistered = %v, want [%s]", got, name)
	}
}

// TestDeregistrationRetriesAndOwnership verifies bounded retries of a
// failed deregistration after a confirmed container removal and that
// identities owned by another scale set are never retried.
func TestDeregistrationRetriesAndOwnership(t *testing.T) {
	c, fake := testController(t)
	reg := &fakeRegistry{def: onlineIdle, deregErr: errors.New("github api unavailable")}
	c.SetRunnerRegistry(reg)
	name, id := provisionOne(t, c, fake)
	// The container exits without a job event: removed, identity pending.
	fake.listResult = []container.Summary{{ID: id, State: testStateExited, Labels: managedLabels(name)}}
	if err := reconcileFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, pending := c.pendingDeregister[name]; !pending {
		t.Fatal("a failed deregistration must be retried")
	}
	if got := c.store.PendingDeregistrations(); len(got) != 1 || got[0] != name {
		t.Fatalf("pending deregistration must be persisted, got %v", got)
	}
	reg.mu.Lock()
	reg.deregErr = nil
	reg.mu.Unlock()
	st := c.pendingDeregister[name]
	st.next = time.Time{}
	c.pendingDeregister[name] = st
	c.retryDeregistrations(context.Background())
	if _, pending := c.pendingDeregister[name]; pending || len(reg.deregs()) != 1 {
		t.Fatalf("retry must deregister the identity (pending=%v, deregistered=%v)", pending, reg.deregs())
	}
	if got := c.store.PendingDeregistrations(); len(got) != 0 {
		t.Fatalf("completed deregistration must leave the persisted list, got %v", got)
	}

	c2, fake2 := testController(t)
	reg2 := &fakeRegistry{def: onlineIdle, notOwned: true}
	c2.SetRunnerRegistry(reg2)
	name2, id2 := provisionOne(t, c2, fake2)
	fake2.listResult = []container.Summary{{ID: id2, State: testStateExited, Labels: managedLabels(name2)}}
	if err := reconcileFromDocker(c2, context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, pending := c2.pendingDeregister[name2]; pending {
		t.Fatal("an identity owned by another scale set must not be retried")
	}
}

// --- Conservative idle recovery (P1) ---------------------------------------

// TestPersistedIdleRecoversAsUnknown verifies that a persisted idle record
// with a running container is recovered as unknown: idle is only meaningful
// with authoritative GitHub confirmation, which a restart cannot assume.
func TestPersistedIdleRecoversAsUnknown(t *testing.T) {
	c, fake := testController(t)
	c.store.Upsert(state.RunnerRecord{
		Name:        "runner-idle",
		ContainerID: "cid-idle",
		Phase:       state.PhaseIdle,
		StartedAt:   time.Now().UTC().Format(time.RFC3339),
	})
	fake.listResult = []container.Summary{
		{ID: "cid-idle", State: stateRunning, Labels: managedLabels("runner-idle")},
	}

	if err := recoverFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	r, ok := c.tracker.Get("runner-idle")
	if !ok {
		t.Fatal("persisted record with a running container must be retained")
	}
	if r.Phase != reconcile.PhaseUnknown {
		t.Fatalf("phase = %s, want unknown: persisted idle is not authoritative across restarts", r.Phase)
	}
	if len(fake.removed) != 0 {
		t.Fatalf("running container must never be removed during recovery: %v", fake.removed)
	}
}

// recoverOne persists a record with the given phase and a running
// container, then runs restart recovery.
func recoverOne(t *testing.T, c *Controller, fake *fakeProvisioner, name, id string, phase state.Phase) {
	t.Helper()
	c.store.Upsert(state.RunnerRecord{
		Name: name, ContainerID: id, Phase: phase,
		StartedAt: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
	})
	fake.listResult = []container.Summary{{ID: id, State: stateRunning, Labels: managedLabels(name)}}
	if err := recoverFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	if r, _ := c.tracker.Get(name); r.Phase != reconcile.PhaseUnknown {
		t.Fatalf("recovered phase = %s, want unknown", r.Phase)
	}
}

// TestRestartWithWarmIdleRunnerScalesToZero verifies that a warm idle
// runner recovered as unknown is resolved to idle from GitHub's status (not
// from container age) and then retired by scale-to-zero, with its identity
// deregistered.
func TestRestartWithWarmIdleRunnerScalesToZero(t *testing.T) {
	c, fake := testController(t)
	reg := &fakeRegistry{def: onlineIdle}
	c.SetRunnerRegistry(reg)
	recoverOne(t, c, fake, "runner-warm", "cid-warm", state.PhaseIdle)
	if c.tracker.Physical() != 1 {
		t.Fatal("the unknown runner must hold capacity until resolved")
	}

	observeNow(t, c, fake, map[string]string{"runner-warm": "cid-warm"})
	if r, _ := c.tracker.Get("runner-warm"); r.Phase != reconcile.PhaseIdle {
		t.Fatalf("phase = %s, want idle (GitHub reports it online and idle)", r.Phase)
	}
	if err := c.scaleTo(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if len(fake.removed) != 1 || fake.removed[0] != "cid-warm" || c.tracker.Physical() != 0 {
		t.Fatalf("scale-to-zero after restart: removed=%v physical=%d", fake.removed, c.tracker.Physical())
	}
	if got := reg.deregs(); len(got) != 1 {
		t.Fatalf("deregistered = %v, want the retired runner", got)
	}
}

const (
	runnerReg = "runner-reg"
	cidReg    = "cid-reg"
)

// TestRestartDuringRegistration verifies a runner that was still
// registering when the controller restarted: it is held as unknown while
// GitHub reports it offline, becomes idle once online, and is removed (and
// deregistered) if it never connects within the registration timeout.
func TestRestartDuringRegistration(t *testing.T) {
	t.Run("connects after restart", func(t *testing.T) {
		c, fake := testController(t)
		reg := &fakeRegistry{def: offline}
		c.SetRunnerRegistry(reg)
		recoverOne(t, c, fake, runnerReg, cidReg, state.PhaseProvisioning)
		observeNow(t, c, fake, map[string]string{runnerReg: cidReg})
		c.reapExpired(context.Background())
		if r, _ := c.tracker.Get(runnerReg); r.Phase != reconcile.PhaseUnknown || len(fake.removed) != 0 {
			t.Fatalf("offline after restart: phase=%s removed=%v, want unknown and kept", r.Phase, fake.removed)
		}
		reg.set(runnerReg, onlineIdle)
		observeNow(t, c, fake, map[string]string{runnerReg: cidReg})
		if r, _ := c.tracker.Get(runnerReg); r.Phase != reconcile.PhaseIdle {
			t.Fatalf("phase = %s, want idle once online", r.Phase)
		}
	})
	t.Run("never connects", func(t *testing.T) {
		c, fake := testController(t)
		reg := &fakeRegistry{def: offline}
		c.SetRunnerRegistry(reg)
		recoverOne(t, c, fake, runnerReg, cidReg, state.PhaseProvisioning)
		observeNow(t, c, fake, map[string]string{runnerReg: cidReg})
		c.tracker.AgeNotReady(runnerReg, c.ss.RegistrationTimeout+time.Minute)
		c.reapExpired(context.Background())
		if len(fake.removed) != 1 || len(reg.deregs()) != 1 {
			t.Fatalf("removed=%v deregistered=%v, want the runner removed and deregistered", fake.removed, reg.deregs())
		}
	})
}

// TestUnknownBusyRunnerIsPreserved verifies that an unknown runner GitHub
// reports busy is never terminated: it becomes running and survives every
// timer.
func TestUnknownBusyRunnerIsPreserved(t *testing.T) {
	c, fake := testController(t)
	c.SetRunnerRegistry(&fakeRegistry{def: onlineBusy})
	recoverOne(t, c, fake, "runner-busy", cidBusy, state.PhaseIdle)
	observeNow(t, c, fake, map[string]string{"runner-busy": cidBusy})
	if r, _ := c.tracker.Get("runner-busy"); r.Phase != reconcile.PhaseRunning {
		t.Fatalf("phase = %s, want running", r.Phase)
	}
	if err := c.scaleTo(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	c.tracker.AgeStart("runner-busy", 24*time.Hour)
	c.reapExpired(context.Background())
	if len(fake.removed) != 0 {
		t.Fatalf("a busy runner must never be removed: %v", fake.removed)
	}
}

// TestUnknownWithoutStatusSourceIsRetained verifies that without an
// authoritative status source an unknown runner is never resolved or
// removed by inference.
func TestUnknownWithoutStatusSourceIsRetained(t *testing.T) {
	c, fake := testController(t)
	c.SetRunnerRegistry(nil)
	recoverOne(t, c, fake, "runner-u", "cid-u", state.PhaseIdle)
	observeNow(t, c, fake, map[string]string{"runner-u": "cid-u"})
	c.tracker.AgeStart("runner-u", 24*time.Hour)
	c.tracker.AgeCreated("runner-u", 24*time.Hour)
	c.reapExpired(context.Background())
	if r, _ := c.tracker.Get("runner-u"); r.Phase != reconcile.PhaseUnknown || len(fake.removed) != 0 {
		t.Fatalf("phase=%s removed=%v, want unknown and retained", r.Phase, fake.removed)
	}
}

// --- Readiness signals ----------------------------------------------------

// TestReadinessDetails verifies the independent readiness signals: Docker
// drops on a failed Docker reconciliation and recovers on the next
// successful Docker operation; a scale set's GitHub session drops on a
// failed or stale poll; the event loop drops when it stops iterating.
func TestReadinessDetails(t *testing.T) {
	c, fake := testController(t)
	m := c.mgr
	d := m.ReadinessDetails()
	if d[ReadyDocker] || d[ReadyScaleSets] || d[ReadyEventLoop] {
		t.Fatalf("nothing has run yet, these signals must be false: %v", d)
	}
	if !d[ReadyState] || !d[ReadyScheduler] {
		t.Fatalf("state and scheduler start healthy: %v", d)
	}

	if err := reconcileFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	if !m.ReadinessDetails()[ReadyDocker] {
		t.Fatal("a successful Docker reconciliation must mark Docker ready")
	}
	fake.listErr = errors.New("docker daemon unreachable")
	if err := reconcileFromDocker(c, context.Background()); err == nil {
		t.Fatal("expected a reconciliation error")
	}
	if m.ReadinessDetails()[ReadyDocker] {
		t.Fatal("a failed Docker reconciliation must mark Docker not ready")
	}
	fake.listErr = nil
	if _, _ = provisionOne(t, c, fake); !m.ReadinessDetails()[ReadyDocker] {
		t.Fatal("a successful Docker operation must restore Docker readiness")
	}

	c.recordSessionPoll(nil)
	if !c.Health().Session || !m.ReadinessDetails()[ReadyScaleSets] || m.Degraded() {
		t.Fatal("a successful poll must mark the session ready")
	}
	c.recordSessionPoll(errors.New("session expired"))
	if c.Health().Session || m.ReadinessDetails()[ReadyScaleSets] {
		t.Fatal("a failed poll must mark the session not ready")
	}
	c.recordSessionPoll(nil)
	c.mu.Lock()
	c.sessionLastOK = time.Now().Add(-2 * sessionStaleAfter)
	c.mu.Unlock()
	if c.Health().Session {
		t.Fatal("a stale session must be not ready")
	}

	m.beat()
	if !m.ReadinessDetails()[ReadyEventLoop] {
		t.Fatal("a fresh heartbeat must mark the event loop ready")
	}
	m.mu.Lock()
	m.loopHeartbeat = time.Now().Add(-4 * m.reconcileInterval)
	m.mu.Unlock()
	if m.ReadinessDetails()[ReadyEventLoop] {
		t.Fatal("a stale event loop must be not ready")
	}
}

// TestObservedSessionRecordsPolls verifies that every message-session poll
// feeds the session readiness signal, except shutdown cancellation.
func TestObservedSessionRecordsPolls(t *testing.T) {
	c, _ := testController(t)
	fs := &errSession{}
	s := &observedSession{Client: fs, ctrl: c}
	if _, err := s.GetMessage(context.Background(), 0, 1); err != nil {
		t.Fatal(err)
	}
	if !c.Health().Session {
		t.Fatal("successful poll must be recorded")
	}
	fs.err = errors.New("unauthorized")
	_, _ = s.GetMessage(context.Background(), 0, 1)
	if c.Health().Session {
		t.Fatal("failed poll must be recorded")
	}
	c.recordSessionPoll(nil)
	fs.err = context.Canceled
	_, _ = s.GetMessage(context.Background(), 0, 1)
	if !c.Health().Session {
		t.Fatal("cancellation is not a session failure")
	}
}

// errSession is a listener.Client whose polls return err.
type errSession struct{ err error }

func (f *errSession) GetMessage(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
	return nil, f.err
}
func (f *errSession) DeleteMessage(context.Context, int) error { return nil }
func (f *errSession) AcquireJobs(context.Context, []int64) ([]int64, error) {
	return nil, nil
}
func (f *errSession) Session() scaleset.RunnerScaleSetSession {
	return scaleset.RunnerScaleSetSession{}
}
