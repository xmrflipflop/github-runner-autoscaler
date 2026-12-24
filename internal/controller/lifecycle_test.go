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
	"github.com/actions/scaleset/listener"
	"github.com/docker/docker/api/types/container"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/reconcile"
)

// TestRecoveredUnknownContainersHoldCapacity is the regression test for the
// capacity accounting defect: two running containers recovered in the
// unknown phase with MAX_RUNNERS=2 already fill the physical limit, so
// reconciliation plus scaling must not create any additional runner. The
// previous Active()-based accounting excluded unknown runners and created
// two more containers (four physical runners against a limit of two).
func TestRecoveredUnknownContainersHoldCapacity(t *testing.T) {
	c, fake := testController(t)
	c.cfg.MaxRunners = 2
	c.tracker = reconcile.NewTracker(reconcile.CapacityPolicy{MaxRunners: 2}, c.cfg.RunnerResourceLimitMode)
	// Started long ago (beyond the idle timeout): their state is ambiguous.
	fake.startedAt = time.Now().Add(-time.Hour)
	fake.listResult = []container.Summary{
		{ID: "cid-u1", State: stateRunning, Labels: managedLabels("runner-u1")},
		{ID: "cid-u2", State: stateRunning, Labels: managedLabels("runner-u2")},
	}

	ctx := context.Background()
	if err := c.recover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.reconcileDocker(ctx); err != nil {
		t.Fatal(err)
	}
	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 5},
	}
	if err := c.handleMessage(ctx, msg); err != nil {
		t.Fatal(err)
	}
	c.tick(ctx)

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
	fake.startedAt = time.Now() // well within the idle timeout
	fake.listResult = []container.Summary{
		{ID: "cid-u", State: stateRunning, Labels: managedLabels("runner-u")},
	}
	ctx := context.Background()
	if err := c.recover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.reconcileDocker(ctx); err != nil {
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
	c.tick(ctx)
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
	c.cfg.MaxRunners = 1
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

	if err := c.reconcileDocker(ctx); err != nil {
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
	c.tick(ctx)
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
	c.tick(context.Background())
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

// scriptedListener stands in for listener.Listener: it delivers messages
// sequentially (the listener never calls Scale concurrently) and then
// returns.
type scriptedListener struct {
	run func(ctx context.Context, s listener.Scaler) error
}

func (l scriptedListener) Run(ctx context.Context, s listener.Scaler) error { return l.run(ctx, s) }

// TestServeSerialisesConcurrentWork drives the real production goroutines
// (serve, the event loop with fast reconciliation ticks, and a listener
// goroutine) while the environment changes underneath: containers crash,
// jobs start and complete and demand fluctuates. Run under -race it proves
// no tracker state is shared unsafely, and it asserts MAX_RUNNERS is never
// exceeded by physically existing containers.
func TestServeSerialisesConcurrentWork(t *testing.T) {
	c, fake := testController(t)
	fake.live = true
	c.reconcileInterval = time.Millisecond

	var crashes atomic.Int32
	l := scriptedListener{run: func(ctx context.Context, s listener.Scaler) error {
		rng := rand.New(rand.NewSource(1)) //nolint:gosec // deterministic test data
		for i := range 300 {
			msg := &scaleset.RunnerScaleSetMessage{
				MessageID:  i,
				Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: rng.Intn(6)},
			}
			fake.mu.Lock()
			for name, id := range fake.created {
				if _, alive := fake.containers[id]; !alive {
					continue
				}
				switch rng.Intn(4) {
				case 0:
					msg.JobStartedMessages = append(msg.JobStartedMessages, &scaleset.JobStarted{RunnerName: name, JobID: "job-" + name})
				case 1:
					msg.JobCompletedMessages = append(msg.JobCompletedMessages, &scaleset.JobCompleted{RunnerName: name, JobID: "job-" + name})
				}
			}
			fake.mu.Unlock()
			if err := s.Scale(ctx, msg); err != nil {
				return err
			}
			time.Sleep(100 * time.Microsecond)
		}
		return nil
	}}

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
			_ = c.Ready()
			time.Sleep(200 * time.Microsecond)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := c.serve(ctx, l)
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatalf("serve: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.maxLive > c.cfg.MaxRunners {
		t.Fatalf("MAX_RUNNERS=%d exceeded: %d containers existed at once", c.cfg.MaxRunners, fake.maxLive)
	}
	if len(fake.created) == 0 || crashes.Load() == 0 {
		t.Fatalf("test exercised nothing: created=%d crashes=%d", len(fake.created), crashes.Load())
	}
}

// TestServeJoinsEventLoopBeforeDrain verifies the reconciliation loop is
// provably stopped before shutdown work begins: no reconciliation pass
// (ListManaged) may run once drain has started removing runners. The
// previous Run cancelled its reconcile goroutine only via defer, after drain
// and the final state write.
func TestServeJoinsEventLoopBeforeDrain(t *testing.T) {
	c, fake := testController(t)
	c.reconcileInterval = time.Millisecond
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

	l := scriptedListener{run: func(context.Context, listener.Scaler) error {
		time.Sleep(15 * time.Millisecond) // let several ticks run
		return nil
	}}
	if err := c.serve(context.Background(), l); err != nil {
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
	l := scriptedListener{run: func(context.Context, listener.Scaler) error { return nil }}
	if err := c.serve(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	if err := c.Scale(context.Background(), nil); !errors.Is(err, errLoopStopped) {
		t.Fatalf("Scale after shutdown = %v, want errLoopStopped", err)
	}
}
