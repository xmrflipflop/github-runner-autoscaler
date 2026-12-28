package controller

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/docker/docker/api/types/container"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/docker"
	gh "github.com/xmrflipflop/github-runner-autoscaler/internal/github"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/reconcile"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/state"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/telemetry"
)

const testInstance = "test-instance"

// Shared test constants (kept as constants to satisfy goconst and keep the
// fixtures consistent across tests).
const (
	testJobID        = "job-1"
	testResultOK     = "succeeded"
	testStateExited  = "exited"
	testLabelManaged = "io.github-runner-autoscaler.managed"
	testLabelInst    = "io.github-runner-autoscaler.instance"
	testLabelRunner  = "io.github-runner-autoscaler.runner-name"
	testLabelLocalID = "io.github-runner-autoscaler.scale-set-local-id"
	testScaleSetName = "docker-ci"
	testTrue         = "true"
	cidA             = "cid-a"
	cidX             = "cid-x"
)

// managedLabels builds the ownership label set used in test fixtures.
func managedLabels(runnerName string) map[string]string {
	return map[string]string{
		testLabelManaged: testTrue,
		testLabelInst:    testInstance,
		testLabelRunner:  runnerName,
	}
}

// fakeProvisioner records container operations without Docker. It is safe
// for concurrent use so the real event loop and listener goroutines can
// drive it under the race detector.
type fakeProvisioner struct {
	mu         sync.Mutex
	created    map[string]string // runner name -> container ID
	removed    []string
	createErr  error
	startFails bool // with createErr: the container is created but not started
	removeErr  error
	startedAt  time.Time
	listResult []container.Summary
	listErr    error

	// When live is true, ListManaged reports the containers created and not
	// yet removed (instead of listResult), and maxLive records the highest
	// number of containers that existed at the same time.
	live        bool
	containers  map[string]container.Summary
	maxLive     int
	events      []string
	removeDelay time.Duration

	// localID, when set, makes the fake behave like one scale set's view of
	// a shared daemon: created containers carry the local scale set ID
	// label and Owns accepts only containers carrying it.
	localID string
	// counter, when set, is shared by the fakes of several scale sets to
	// observe the number of containers alive across all of them.
	counter *liveCounter

	// strict, when set, classifies containers with the production
	// ownership rules (docker.ClassifyLabels) against this identity and the
	// known remote ID (resolved, else expected); created containers then
	// carry the complete identity.
	strict     *docker.Owner
	resolvedID int
	expectedID int
	// createHook, when set, runs inside CreateRunner (for example to model
	// a container appearing late after an ambiguous creation).
	createHook func(name string) (string, error, bool)
}

// liveCounter counts containers alive across several fakes (one shared
// daemon) and records the maximum.
type liveCounter struct {
	mu      sync.Mutex
	live    int
	maxLive int
}

func (l *liveCounter) add(d int) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.live += d
	if l.live > l.maxLive {
		l.maxLive = l.live
	}
}

func (l *liveCounter) max() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.maxLive
}

// Owns implements RunnerProvisioner.Owns.
func (f *fakeProvisioner) Owns(labels map[string]string) bool {
	o := f.Classify(labels)
	return o == docker.Owned || o == docker.Unverified
}

// Classify implements RunnerProvisioner.Classify.
func (f *fakeProvisioner) Classify(labels map[string]string) docker.Ownership {
	f.mu.Lock()
	strict, known := f.strict, f.resolvedID
	if known == 0 {
		known = f.expectedID
	}
	f.mu.Unlock()
	if strict != nil {
		return docker.ClassifyLabels(labels, testInstance, *strict, known)
	}
	if labels[testLabelManaged] != testTrue {
		return docker.NotOwned
	}
	if f.localID == "" || labels[testLabelLocalID] == f.localID {
		return docker.Owned
	}
	return docker.NotOwned
}

// SetScaleSetIdentity mirrors docker.ScaleSetProvisioner.
func (f *fakeProvisioner) SetScaleSetIdentity(id int, _ string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolvedID = id
}

// SetExpectedScaleSetID mirrors docker.ScaleSetProvisioner.
func (f *fakeProvisioner) SetExpectedScaleSetID(id int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expectedID = id
}

// ListAll implements DockerDaemon for single-scale-set tests.
func (f *fakeProvisioner) ListAll(ctx context.Context) ([]container.Summary, error) {
	return f.ListManaged(ctx)
}

func newFake() *fakeProvisioner {
	return &fakeProvisioner{
		created:    map[string]string{},
		containers: map[string]container.Summary{},
		startedAt:  time.Now(),
	}
}

func (f *fakeProvisioner) EnsureImage(context.Context) error { return nil }

func (f *fakeProvisioner) CreateRunner(_ context.Context, name, _, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "create")
	if f.createHook != nil {
		if id, err, handled := f.createHook(name); handled {
			return id, err
		}
	}
	if f.createErr != nil && !f.startFails {
		return "", f.createErr
	}
	id := "cid-" + name
	state := container.ContainerState("running")
	if f.startFails {
		state = "created"
	}
	labels := f.labelsLocked(name)
	f.containers[id] = container.Summary{ID: id, State: state, Labels: labels}
	f.counter.add(1)
	if len(f.containers) > f.maxLive {
		f.maxLive = len(f.containers)
	}
	if f.startFails {
		return id, f.createErr
	}
	f.created[name] = id
	return id, nil
}

// labelsLocked returns the labels of a container created for name.
// Callers hold f.mu.
func (f *fakeProvisioner) labelsLocked(name string) map[string]string {
	labels := managedLabels(name)
	if f.localID != "" {
		labels[testLabelLocalID] = f.localID
	}
	if f.strict != nil {
		labels[testLabelLocalID] = f.strict.LocalID
		labels[docker.LabelGitHubURL] = f.strict.GitHubURL
		labels[docker.LabelScaleSet] = strconv.Itoa(max(f.resolvedID, 1))
		labels[docker.LabelScaleSetName] = f.strict.Name
	}
	return labels
}

// addContainer adds a container to a live fake (for example one that
// appears late after an ambiguous creation).
func (f *fakeProvisioner) addContainer(id, name string, state container.ContainerState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers[id] = container.Summary{ID: id, State: state, Labels: f.labelsLocked(name)}
	f.counter.add(1)
}

func (f *fakeProvisioner) Remove(_ context.Context, containerID string) error {
	f.mu.Lock()
	f.events = append(f.events, "remove")
	delay := f.removeDelay
	f.mu.Unlock()
	time.Sleep(delay)

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removeErr != nil {
		return f.removeErr
	}
	if s, ok := f.containers[containerID]; ok && f.strict != nil {
		known := f.resolvedID
		if known == 0 {
			known = f.expectedID
		}
		switch docker.ClassifyLabels(s.Labels, testInstance, *f.strict, known) {
		case docker.Owned:
		case docker.Unverified:
			return docker.ErrOwnershipUnverified
		default:
			return errors.New("refusing to remove a container not owned by this scale set")
		}
	}
	f.removed = append(f.removed, containerID)
	if _, ok := f.containers[containerID]; ok {
		f.counter.add(-1)
	}
	delete(f.containers, containerID)
	return nil
}

func (f *fakeProvisioner) ListManaged(context.Context) ([]container.Summary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "list")
	if f.listErr != nil {
		return nil, f.listErr
	}
	if !f.live {
		return f.listResult, nil
	}
	out := make([]container.Summary, 0, len(f.containers))
	for _, s := range f.containers {
		out = append(out, s)
	}
	return out, nil
}

func (f *fakeProvisioner) IsRunning(context.Context, string) (bool, error) { return true, nil }

func (f *fakeProvisioner) StartedAt(context.Context, string) (time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.startedAt, nil
}

func (f *fakeProvisioner) Close() {}

// setState changes the Docker state of a live container (for example to
// simulate a crash).
func (f *fakeProvisioner) setState(id string, state container.ContainerState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.containers[id]; ok {
		s.State = state
		f.containers[id] = s
	}
}

func (f *fakeProvisioner) createdCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.created)
}

func (f *fakeProvisioner) removedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.removed)
}

func testController(t *testing.T) (*Controller, *fakeProvisioner) {
	t.Helper()
	cfg := testConfig(3, 3)
	m, fakes := newTestManager(t, cfg, testScaleSet(config.LegacyScaleSetID, 3))
	fakes[0].localID = ""
	c := m.pools[0]
	return c, fakes[0]
}

// testConfig returns infrastructure configuration with the given global
// limits.
func testConfig(maxRunners, maxConcurrent int) *config.Config {
	return &config.Config{
		Source:                   config.SourceFile,
		ControllerInst:           testInstance,
		ShutdownTimeout:          5 * time.Second,
		RunnerResourceLimitMode:  config.LimitModeAggregate,
		RequireRootlessDocker:    true,
		RequireRunnerImageDigest: true,
		DockerHost:               "unix:///run/ci-docker/docker.sock",
		LogLevel:                 "info",
		LogFormat:                "json",
		Global: config.Global{
			MaxRunners:                maxRunners,
			MaxConcurrentProvisioning: maxConcurrent,
			Scheduling:                config.SchedulingRoundRobin,
		},
	}
}

// testScaleSet returns a scale set configuration in its own repository.
func testScaleSet(id string, maxRunners int) config.ScaleSet {
	scope, err := config.ParseScope("https://github.com/owner/" + id)
	if err != nil {
		panic(err)
	}
	return config.ScaleSet{
		ID:                        id,
		Scope:                     scope,
		Name:                      testScaleSetName,
		RunnerGroup:               "Default",
		Authentication:            "app",
		MaxRunners:                maxRunners,
		MaxConcurrentProvisioning: maxRunners,
		RegistrationTimeout:       5 * time.Minute,
		IdleTimeout:               10 * time.Minute,
		MaxLifetime:               6 * time.Hour,
		AdoptLegacyRunners:        id == config.LegacyScaleSetID,
	}
}

// fakeDaemon is the daemon-wide view over the fakes of several scale sets.
type fakeDaemon struct {
	fakes []*fakeProvisioner
	extra []container.Summary // containers of no configured scale set
}

func (d *fakeDaemon) EnsureImage(context.Context) error { return nil }

func (d *fakeDaemon) ListAll(ctx context.Context) ([]container.Summary, error) {
	out := append([]container.Summary(nil), d.extra...)
	for _, f := range d.fakes {
		list, err := f.ListManaged(ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, list...)
	}
	return out, nil
}

// newTestManager builds a Manager with one fake provisioner per scale set
// (sharing one live-container counter), fake JIT configuration, and a fake
// GitHub registry reporting every runner online and idle (tests exercising
// unconfirmed, offline or busy paths override it). Every scale set starts
// resolved (remote scale set ID 1).
func newTestManager(t *testing.T, cfg *config.Config, scaleSets ...config.ScaleSet) (*Manager, []*fakeProvisioner) {
	t.Helper()
	registry := security.NewSecretRegistry()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store, err := state.Open("", cfg.ControllerInst)
	if err != nil {
		t.Fatal(err)
	}
	counter := &liveCounter{}
	daemon := &fakeDaemon{}
	deps := Deps{Config: cfg, Daemon: daemon, Store: store, Registry: registry, Logger: logger, Metrics: telemetry.New()}
	var fakes []*fakeProvisioner
	for _, ss := range scaleSets {
		f := newFake()
		f.localID = ss.ID
		f.counter = counter
		fakes = append(fakes, f)
		deps.ScaleSets = append(deps.ScaleSets, ScaleSetDeps{Config: ss, Provisioner: f})
	}
	daemon.fakes = fakes
	m, err := NewManager(deps)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range m.pools {
		c.SetJITProvider(fakeJIT{})
		c.SetRunnerRegistry(&fakeRegistry{def: onlineIdle})
		c.scaleSetID = 1
	}
	// As after Manager.recover: the startup inventory established global
	// accounting.
	m.inventoryOK = true
	return m, fakes
}

// setMaxRunners changes a single-scale-set test controller's limit (scale
// set and global).
func setMaxRunners(c *Controller, n int) {
	c.ss.MaxRunners = n
	c.mgr.cfg.Global.MaxRunners = n
	c.tracker = reconcile.NewTracker(reconcile.CapacityPolicy{MaxRunners: n, MinIdleRunners: c.ss.MinIdleRunners}, c.cfg.RunnerResourceLimitMode)
}

// useStore replaces a test controller's state store.
func useStore(c *Controller, store *state.Store) {
	c.mgr.store = store
	c.store = store.ScaleSet(c.ss.ID)
}

type fakeJIT struct{}

func (fakeJIT) GenerateJITConfig(_ context.Context, _ int, name string) (string, error) {
	return "jit-config-for-" + name, nil
}

// Runner status fixtures for fakeRegistry.
var (
	onlineIdle = gh.RunnerStatus{Exists: true, ID: 7, Online: true}
	onlineBusy = gh.RunnerStatus{Exists: true, ID: 7, Online: true, Busy: true}
	offline    = gh.RunnerStatus{Exists: true, ID: 7} // identity created by the JIT config, process not connected
	absent     = gh.RunnerStatus{}
)

// fakeRegistry is a RunnerRegistry fake: per-runner status (def for
// runners without an entry), an optional lookup error, and a record of
// deregistrations.
type fakeRegistry struct {
	mu           sync.Mutex
	def          gh.RunnerStatus
	status       map[string]gh.RunnerStatus
	err          error
	calls        int
	deregErr     error
	notOwned     bool
	deregBusy    bool         // GitHub refuses: job assigned or running (JobStillRunningException)
	onDereg      func(string) // called before each deregistration attempt
	deregCalls   int
	deregistered []string
}

func (f *fakeRegistry) RunnerStatus(_ context.Context, name string) (gh.RunnerStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return gh.RunnerStatus{}, f.err
	}
	if st, ok := f.status[name]; ok {
		return st, nil
	}
	return f.def, nil
}

func (f *fakeRegistry) set(name string, st gh.RunnerStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.status == nil {
		f.status = map[string]gh.RunnerStatus{}
	}
	f.status[name] = st
}

func (f *fakeRegistry) DeregisterRunner(_ context.Context, name string, _ int) (bool, error) {
	f.mu.Lock()
	hook := f.onDereg
	f.mu.Unlock()
	if hook != nil {
		hook(name)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deregCalls++
	if f.deregErr != nil {
		return false, f.deregErr
	}
	if f.notOwned {
		return false, gh.ErrRunnerNotOwned
	}
	if f.deregBusy {
		return false, gh.ErrRunnerBusy
	}
	f.deregistered = append(f.deregistered, name)
	return true, nil
}

func (f *fakeRegistry) deregs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deregistered...)
}

func TestScaleToZeroWhenIdle(t *testing.T) {
	c, fake := testController(t)

	// Initial message with zero jobs: no runners should be created.
	msg := &scaleset.RunnerScaleSetMessage{
		MessageID: listenerInitialMessageID(),
		Statistics: &scaleset.RunnerScaleSetStatistic{
			TotalAssignedJobs: 0,
			TotalRunningJobs:  0,
		},
	}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if len(fake.created) != 0 {
		t.Fatalf("expected no runners when idle, got %v", fake.created)
	}
}

func TestScaleUpOnAssignedJobs(t *testing.T) {
	c, fake := testController(t)

	msg := &scaleset.RunnerScaleSetMessage{
		MessageID: 1,
		Statistics: &scaleset.RunnerScaleSetStatistic{
			TotalAssignedJobs: 2,
			TotalRunningJobs:  0,
		},
	}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if len(fake.created) != 2 {
		t.Fatalf("expected 2 runners for 2 assigned jobs, got %d", len(fake.created))
	}
	if c.tracker.Total() != 2 {
		t.Fatalf("tracker total = %d", c.tracker.Total())
	}
}

func TestScaleUpRespectsMaxRunners(t *testing.T) {
	c, fake := testController(t)

	msg := &scaleset.RunnerScaleSetMessage{
		MessageID: 1,
		Statistics: &scaleset.RunnerScaleSetStatistic{
			TotalAssignedJobs: 100,
		},
	}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if len(fake.created) != c.ss.MaxRunners {
		t.Fatalf("expected %d runners (max), got %d", c.ss.MaxRunners, len(fake.created))
	}
}

func TestJobCompletedRemovesRunner(t *testing.T) {
	c, fake := testController(t)

	// Provision one runner first.
	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	var runnerName string
	for name := range fake.created {
		runnerName = name
	}

	completed := &scaleset.RunnerScaleSetMessage{
		MessageID: 2,
		JobCompletedMessages: []*scaleset.JobCompleted{
			{RunnerName: runnerName, JobID: testJobID, Result: testResultOK},
		},
		Statistics: &scaleset.RunnerScaleSetStatistic{},
	}
	if err := c.handleMessage(context.Background(), completed); err != nil {
		t.Fatal(err)
	}
	if len(fake.removed) != 1 {
		t.Fatalf("expected 1 removal, got %d", len(fake.removed))
	}
	if c.tracker.Total() != 0 {
		t.Fatalf("tracker should be empty, got %d", c.tracker.Total())
	}
}

func TestDuplicateJobCompletedIsIdempotent(t *testing.T) {
	c, fake := testController(t)

	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	var runnerName string
	for name := range fake.created {
		runnerName = name
	}

	completed := &scaleset.RunnerScaleSetMessage{
		MessageID: 2,
		JobCompletedMessages: []*scaleset.JobCompleted{
			{RunnerName: runnerName, JobID: testJobID},
		},
	}
	if err := c.handleMessage(context.Background(), completed); err != nil {
		t.Fatal(err)
	}
	// Redelivered message: runner already removed, must not error or remove again.
	if err := c.handleMessage(context.Background(), completed); err != nil {
		t.Fatalf("duplicate completion should be idempotent: %v", err)
	}
	if len(fake.removed) != 1 {
		t.Fatalf("expected exactly 1 removal, got %d", len(fake.removed))
	}
}

func TestJobStartedOnUntrackedRunnerIsIgnored(t *testing.T) {
	c, _ := testController(t)

	msg := &scaleset.RunnerScaleSetMessage{
		MessageID: 1,
		JobStartedMessages: []*scaleset.JobStarted{
			{RunnerName: "unknown-runner", JobID: "job-x"},
		},
		Statistics: &scaleset.RunnerScaleSetStatistic{},
	}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatalf("untracked runner events must not fail: %v", err)
	}
}

func TestShutdownStopsProvisioning(t *testing.T) {
	c, fake := testController(t)
	c.mgr.beginShutdown()

	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 5},
	}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if len(fake.created) != 0 {
		t.Fatalf("no runners may be provisioned after shutdown begins, got %d", len(fake.created))
	}
}

func TestRecoverPreservesRunningContainers(t *testing.T) {
	c, fake := testController(t)
	fake.listResult = []container.Summary{
		{
			ID:     "cid-running",
			State:  "running",
			Labels: managedLabels("runner-recovered"),
		},
	}

	if err := recoverFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fake.removed) != 0 {
		t.Fatalf("running containers must be preserved, removed: %v", fake.removed)
	}
	r, ok := c.tracker.Get("runner-recovered")
	if !ok {
		t.Fatal("recovered runner not tracked")
	}
	// A discovered running container with no persisted running state is
	// recovered as unknown, never idle: it may be executing a legitimate job
	// whose events were lost across the restart. It is never removed
	// automatically until its state is confirmed.
	if r.Phase != reconcile.PhaseUnknown {
		t.Fatalf("recovered phase = %s, want unknown (safe classification)", r.Phase)
	}
}

func TestRecoverRemovesStaleContainers(t *testing.T) {
	c, fake := testController(t)
	fake.listResult = []container.Summary{
		{
			ID:     cidDead,
			State:  testStateExited,
			Labels: managedLabels("runner-dead"),
		},
	}

	if err := recoverFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fake.removed) != 1 || fake.removed[0] != cidDead {
		t.Fatalf("stale container should be removed, got %v", fake.removed)
	}
}

func TestCreateRunnerFailureIsContained(t *testing.T) {
	c, fake := testController(t)
	// Make provisioning fail; Scale must not crash and must not leave the
	// tracker in a broken state.
	fake.createErr = errors.New("docker unavailable")

	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatalf("provisioning failure must be contained: %v", err)
	}
}

func listenerInitialMessageID() int { return -1 }

// TestFailedProvisioningReleasesCapacity verifies that a provisioning
// failure does not permanently consume runner capacity: an ambiguous
// creation failure holds capacity only until reconciliation confirms no
// container exists, after which a replacement is provisioned.
func TestFailedProvisioningReleasesCapacity(t *testing.T) {
	c, fake := testController(t)
	setMaxRunners(c, 2)

	// First pass: container creation fails without returning an ID.
	fake.createErr = errors.New("docker unavailable")
	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if c.tracker.Physical() != 1 {
		t.Fatalf("ambiguous creation must hold capacity until confirmed, physical = %d", c.tracker.Physical())
	}

	// One listing without the container is not proof of absence: the
	// daemon may still be creating it, so the reservation is held.
	if err := reconcileFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.tracker.Physical() != 1 {
		t.Fatalf("ambiguous creation released after one listing, physical = %d", c.tracker.Physical())
	}
	// After the hold window and repeated complete inventories without the
	// container, the creation is confirmed absent and capacity is released.
	for name := range c.tracker.All() {
		c.tracker.AgeAmbiguous(name, ambiguousCreateHold)
	}
	if err := reconcileFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.tracker.Physical() != 0 {
		t.Fatalf("confirmed-absent runner must not consume capacity, physical = %d", c.tracker.Physical())
	}

	// Second pass: provisioning succeeds again. Reset the backoff state so
	// the retry gate does not interfere with this test's focus on capacity
	// accounting.
	fake.createErr = nil
	c.mu.Lock()
	c.provisionFailures = 0
	c.mu.Unlock()
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if c.tracker.Physical() != 1 {
		t.Fatalf("expected recovery to provision a runner after failure, physical = %d", c.tracker.Physical())
	}
	if len(fake.created) != 1 {
		t.Fatalf("expected one created runner, got %d", len(fake.created))
	}
}

// TestCleanupRetryOnRedeliveredCompletion verifies that a completion message
// redelivered after a failed Docker removal resumes cleanup instead of
// rejecting the cleaning->cleaning transition.
func TestCleanupRetryOnRedeliveredCompletion(t *testing.T) {
	c, fake := testController(t)

	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	var runnerName string
	for name := range fake.created {
		runnerName = name
	}

	completed := &scaleset.RunnerScaleSetMessage{
		MessageID: 2,
		JobCompletedMessages: []*scaleset.JobCompleted{
			{RunnerName: runnerName, JobID: testJobID},
		},
	}

	// First delivery: removal fails. The record must stay in cleaning,
	// still holding capacity, and the failure must not be returned: an
	// error from Scale stops the listener and the whole controller.
	fake.removeErr = errors.New("docker busy")
	if err := c.handleMessage(context.Background(), completed); err != nil {
		t.Fatalf("removal failure must be retried by reconciliation, not returned: %v", err)
	}
	if c.tracker.Physical() != 1 {
		t.Fatalf("capacity must stay held until removal is confirmed, physical = %d", c.tracker.Physical())
	}
	r, ok := c.tracker.Get(runnerName)
	if !ok {
		t.Fatal("runner record must be retained while cleanup is pending")
	}
	if r.Phase != reconcile.PhaseCleaning {
		t.Fatalf("phase = %s, want cleaning", r.Phase)
	}

	// Redelivery: cleanup resumes and succeeds.
	fake.removeErr = nil
	if err := c.handleMessage(context.Background(), completed); err != nil {
		t.Fatalf("redelivered completion must resume cleanup: %v", err)
	}
	if _, ok := c.tracker.Get(runnerName); ok {
		t.Fatal("runner record must be removed after successful cleanup")
	}
}

// TestScaleDownRetiresSurplusIdle verifies that when demand drops the
// controller actively retires surplus idle runners instead of waiting for
// the idle timeout, while preserving running runners.
func TestScaleDownRetiresSurplusIdle(t *testing.T) {
	c, fake := testController(t)

	// Provision two runners.
	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2},
	}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if c.tracker.Physical() != 2 {
		t.Fatalf("expected 2 runners, got %d", c.tracker.Physical())
	}

	// Mark one as running so it is preserved.
	var names []string
	for name := range fake.created {
		names = append(names, name)
	}
	runningName := names[0]
	started := &scaleset.JobStarted{RunnerName: runningName, JobID: "job-run"}
	startMsg := &scaleset.RunnerScaleSetMessage{
		MessageID:          2,
		JobStartedMessages: []*scaleset.JobStarted{started},
		Statistics:         &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2},
	}
	if err := c.handleMessage(context.Background(), startMsg); err != nil {
		t.Fatal(err)
	}

	// Demand drops to one job: the idle surplus runner is retired, the
	// running one is preserved.
	dropMsg := &scaleset.RunnerScaleSetMessage{
		MessageID:  3,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}
	if err := c.handleMessage(context.Background(), dropMsg); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.tracker.Get(runningName); !ok {
		t.Fatal("running runner must be preserved during scale-down")
	}
	if c.tracker.Physical() != 1 {
		t.Fatalf("expected surplus idle runner retired, active = %d", c.tracker.Physical())
	}
}

// TestRecoverDropsStaleStateRecords verifies that a persisted runner record
// whose container no longer exists is dropped during recovery.
func TestRecoverDropsStaleStateRecords(t *testing.T) {
	c, _ := testController(t)
	// Persist a record for a container that does not exist in Docker.
	c.store.Upsert(state.RunnerRecord{Name: "stale-runner", ContainerID: "cid-gone", Phase: state.PhaseIdle})
	if err := c.store.Flush(); err != nil {
		t.Fatal(err)
	}
	// Re-open a controller sharing the same store to simulate a restart
	// (no containers discovered).
	c2, _ := testController(t)
	useStore(c2, c.mgr.store)

	if err := recoverFromDocker(c2, context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := c2.tracker.Get("stale-runner"); ok {
		t.Fatal("stale state record must be dropped when its container is gone")
	}
}

// TestRecoverUnknownRunningContainerIsNeverRemoved verifies that a running
// container discovered without persisted running state is recovered as
// unknown and is never removed by reconciliation.
func TestRecoverUnknownRunningContainerIsNeverRemoved(t *testing.T) {
	c, fake := testController(t)
	fake.listResult = []container.Summary{
		{
			ID:     "cid-unknown",
			State:  "running",
			Labels: managedLabels("runner-unknown"),
		},
	}
	if err := recoverFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	r, ok := c.tracker.Get("runner-unknown")
	if !ok {
		t.Fatal("running container must be tracked")
	}
	if r.Phase != reconcile.PhaseUnknown {
		t.Fatalf("phase = %s, want unknown", r.Phase)
	}
	// A reconcile pass must not remove the unknown running container.
	if err := reconcileFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fake.removed) != 0 {
		t.Fatalf("unknown running container must never be removed, removed: %v", fake.removed)
	}
	if _, ok := c.tracker.Get("runner-unknown"); !ok {
		t.Fatal("unknown runner must remain tracked")
	}
}

// TestReconcileDockerRemovesExitedRunner verifies the continuous
// reconciliation loop removes a runner whose container exited (crash, OOM,
// daemon restart) even without a GitHub job event.
func TestReconcileDockerRemovesExitedRunner(t *testing.T) {
	c, fake := testController(t)

	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	var runnerName, containerID string
	for name, id := range fake.created {
		runnerName, containerID = name, id
	}

	// The container exits (crashed) without any job event.
	fake.listResult = []container.Summary{
		{
			ID:     containerID,
			State:  testStateExited,
			Labels: managedLabels(runnerName),
		},
	}
	if err := reconcileFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.tracker.Get(runnerName); ok {
		t.Fatal("exited runner record must be released by reconciliation")
	}
	if c.tracker.Physical() != 0 {
		t.Fatalf("capacity must be released, active = %d", c.tracker.Physical())
	}
}

// TestReconcileDockerPreservesRunningRunner verifies that reconciliation
// never removes a runner the tracker believes is running while its job
// completion event may still arrive: the first observation of the container
// exit only starts the bounded grace window, and the runner is preserved
// until either the completion event or the grace expiry removes it.
func TestReconcileDockerPreservesRunningRunner(t *testing.T) {
	c, fake := testController(t)

	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	var runnerName, containerID string
	for name, id := range fake.created {
		runnerName, containerID = name, id
	}

	startMsg := &scaleset.RunnerScaleSetMessage{
		MessageID:          2,
		JobStartedMessages: []*scaleset.JobStarted{{RunnerName: runnerName, JobID: testJobID}},
		Statistics:         &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}
	if err := c.handleMessage(context.Background(), startMsg); err != nil {
		t.Fatal(err)
	}

	// Container exited but the tracker still believes a job is running.
	fake.listResult = []container.Summary{
		{
			ID:     containerID,
			State:  testStateExited,
			Labels: managedLabels(runnerName),
		},
	}
	if err := reconcileFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.tracker.Get(runnerName); !ok {
		t.Fatal("running runner must be preserved until job completion is delivered")
	}
	if len(fake.removed) != 0 {
		t.Fatalf("running runner must not be removed, removed: %v", fake.removed)
	}

	// The completion event arrives within the grace window: normal removal.
	completed := &scaleset.RunnerScaleSetMessage{
		MessageID:            3,
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: runnerName, JobID: testJobID, Result: testResultOK}},
	}
	if err := c.handleMessage(context.Background(), completed); err != nil {
		t.Fatal(err)
	}
	if len(fake.removed) != 1 {
		t.Fatalf("completion event must remove the runner, removed: %v", fake.removed)
	}
}

// TestReconcileDockerBoundedExitRecovery verifies that a running runner
// whose container exited is cleaned up after the grace window even when the
// GitHub completion event never arrives, and that the window is bounded by
// the first exit observation (not extended by later passes).
func TestReconcileDockerBoundedExitRecovery(t *testing.T) {
	c, fake := testController(t)

	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	var runnerName, containerID string
	for name, id := range fake.created {
		runnerName, containerID = name, id
	}
	startMsg := &scaleset.RunnerScaleSetMessage{
		MessageID:          2,
		JobStartedMessages: []*scaleset.JobStarted{{RunnerName: runnerName, JobID: testJobID}},
	}
	if err := c.handleMessage(context.Background(), startMsg); err != nil {
		t.Fatal(err)
	}

	exited := []container.Summary{
		{ID: containerID, State: testStateExited, Labels: managedLabels(runnerName)},
	}
	fake.listResult = exited
	if err := reconcileFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fake.removed) != 0 {
		t.Fatalf("first exit observation must only start the grace window, removed: %v", fake.removed)
	}
	r, ok := c.tracker.Get(runnerName)
	if !ok || r.ExitObservedAt.IsZero() {
		t.Fatal("exit observation must be recorded on the runner")
	}
	if r.Phase != reconcile.PhaseRunning {
		t.Fatalf("phase = %s, want running while the grace window is open", r.Phase)
	}
	// A second pass inside the grace window must not remove or extend the
	// window: the deadline stays anchored to the first observation.
	first := r.ExitObservedAt
	if err := reconcileFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fake.removed) != 0 {
		t.Fatalf("grace window must stay open, removed: %v", fake.removed)
	}
	r2, _ := c.tracker.Get(runnerName)
	if !r2.ExitObservedAt.Equal(first) {
		t.Fatalf("exit observation moved from %s to %s; the window must not be extended", first, r2.ExitObservedAt)
	}

	// Age the recorded observation beyond the grace window: the next pass
	// removes the runner even without a completion event.
	c.tracker.AgeExitObservation(runnerName, exitedGrace+time.Minute)

	if err := reconcileFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	// The fake records every Remove call; a confirmed removal must happen
	// exactly once (Remove itself is idempotent against a real daemon).
	if len(fake.removed) == 0 {
		t.Fatal("expired grace must remove the runner")
	}
	for _, id := range fake.removed {
		if id != containerID {
			t.Fatalf("unexpected container removed: %s", id)
		}
	}
	if _, ok := c.tracker.Get(runnerName); ok {
		t.Fatal("record must be released after confirmed removal")
	}
}

// TestScaleDownUsesAssignedJobsAlone verifies that TotalAssignedJobs is not
// added to TotalRunningJobs (which would double-count running work).
func TestScaleDownUsesAssignedJobsAlone(t *testing.T) {
	c, fake := testController(t)
	setMaxRunners(c, 5)

	// One assigned job that is also running: assigned=1, running=1.
	// Demand must be 1 runner, not 2.
	msg := &scaleset.RunnerScaleSetMessage{
		MessageID: 1,
		Statistics: &scaleset.RunnerScaleSetStatistic{
			TotalAssignedJobs: 1,
			TotalRunningJobs:  1,
		},
	}
	if err := c.handleMessage(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if len(fake.created) != 1 {
		t.Fatalf("expected exactly 1 runner for 1 assigned+running job, got %d", len(fake.created))
	}
}

// TestBackoffIsBounded verifies the backoff function stays bounded (base
// 500ms doubling to a 30s cap, plus up to 25% jitter) and that the jittered
// value never exceeds the cap by more than the jitter fraction.
func TestBackoffIsBounded(t *testing.T) {
	const cap = 30 * time.Second
	for attempt := 1; attempt <= 12; attempt++ {
		for range 20 {
			d := Backoff(attempt)
			if d <= 0 {
				t.Fatalf("non-positive backoff at attempt %d: %v", attempt, d)
			}
			// Cap plus at most 25% jitter.
			if d > cap+cap/4 {
				t.Fatalf("backoff unbounded at attempt %d: %v", attempt, d)
			}
		}
	}
	// Early attempts grow: attempt 1 (~0.5-0.625s) is below the cap.
	if d := Backoff(1); d >= cap {
		t.Fatalf("attempt 1 backoff reached the cap: %v", d)
	}
}
