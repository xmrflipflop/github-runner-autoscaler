package controller

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/docker/docker/api/types/container"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/reconcile"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/state"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/telemetry"
)

const testInstance = "test-instance"

// fakeProvisioner records container operations without Docker.
type fakeProvisioner struct {
	mu         sync.Mutex
	created    map[string]string // runner name -> container ID
	removed    []string
	createErr  error
	startedAt  time.Time
	listResult []container.Summary
}

func newFake() *fakeProvisioner {
	return &fakeProvisioner{created: map[string]string{}, startedAt: time.Now()}
}

func (f *fakeProvisioner) EnsureImage(context.Context) error { return nil }

func (f *fakeProvisioner) CreateRunner(_ context.Context, name, _, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return "", f.createErr
	}
	id := "cid-" + name
	f.created[name] = id
	return id, nil
}

func (f *fakeProvisioner) Remove(_ context.Context, containerID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, containerID)
	return nil
}

func (f *fakeProvisioner) ListManaged(context.Context) ([]container.Summary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listResult, nil
}

func (f *fakeProvisioner) IsRunning(context.Context, string) (bool, error) { return true, nil }

func (f *fakeProvisioner) StartedAt(context.Context, string) (time.Time, error) {
	return f.startedAt, nil
}

func (f *fakeProvisioner) Close() {}

func testController(t *testing.T) (*Controller, *fakeProvisioner) {
	t.Helper()
	cfg := &config.Config{
		ControllerInst:            testInstance,
		ScaleSetName:              "docker-ci",
		MaxRunners:                3,
		MinIdleRunners:            0,
		MaxConcurrentP:            3,
		RunnerIdleTimeout:         10 * time.Minute,
		RunnerMaxLifetime:         6 * time.Hour,
		RunnerRegistrationTimeout: 5 * time.Minute,
		ShutdownTimeout:           5 * time.Second,
		RunnerResourceLimitMode:   config.LimitModeAggregate,
		RequireRootlessDocker:     true,
		RequireRunnerImageDigest:  true,
		DockerHost:                "unix:///run/ci-docker/docker.sock",
		LogLevel:                  "info",
		LogFormat:                 "json",
	}
	registry := security.NewSecretRegistry()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store, err := state.Open("", cfg.ControllerInst)
	if err != nil {
		t.Fatal(err)
	}
	fake := newFake()
	c := New(cfg, nil, fake, store, registry, logger, telemetry.New())
	c.SetJITProvider(fakeJIT{})
	c.scaleSetID = 1
	return c, fake
}

type fakeJIT struct{}

func (fakeJIT) GenerateJITConfig(_ context.Context, _ int, name string) (string, error) {
	return "jit-config-for-" + name, nil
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
	if err := c.Scale(context.Background(), msg); err != nil {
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
	if err := c.Scale(context.Background(), msg); err != nil {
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
	if err := c.Scale(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if len(fake.created) != c.cfg.MaxRunners {
		t.Fatalf("expected %d runners (max), got %d", c.cfg.MaxRunners, len(fake.created))
	}
}

func TestJobCompletedRemovesRunner(t *testing.T) {
	c, fake := testController(t)

	// Provision one runner first.
	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}
	if err := c.Scale(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	var runnerName string
	for name := range fake.created {
		runnerName = name
	}

	completed := &scaleset.RunnerScaleSetMessage{
		MessageID: 2,
		JobCompletedMessages: []*scaleset.JobCompleted{
			{RunnerName: runnerName, JobID: "job-1", Result: "succeeded"},
		},
		Statistics: &scaleset.RunnerScaleSetStatistic{},
	}
	if err := c.Scale(context.Background(), completed); err != nil {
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
	if err := c.Scale(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	var runnerName string
	for name := range fake.created {
		runnerName = name
	}

	completed := &scaleset.RunnerScaleSetMessage{
		MessageID: 2,
		JobCompletedMessages: []*scaleset.JobCompleted{
			{RunnerName: runnerName, JobID: "job-1"},
		},
	}
	if err := c.Scale(context.Background(), completed); err != nil {
		t.Fatal(err)
	}
	// Redelivered message: runner already removed, must not error or remove again.
	if err := c.Scale(context.Background(), completed); err != nil {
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
	if err := c.Scale(context.Background(), msg); err != nil {
		t.Fatalf("untracked runner events must not fail: %v", err)
	}
}

func TestShutdownStopsProvisioning(t *testing.T) {
	c, fake := testController(t)
	c.beginShutdown()

	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 5},
	}
	if err := c.Scale(context.Background(), msg); err != nil {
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
			Labels: map[string]string{"io.github-runner-autoscaler.managed": "true", "io.github-runner-autoscaler.instance": "test-instance", "io.github-runner-autoscaler.runner-name": "runner-recovered"},
		},
	}

	if err := c.recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fake.removed) != 0 {
		t.Fatalf("running containers must be preserved, removed: %v", fake.removed)
	}
	r, ok := c.tracker.Get("runner-recovered")
	if !ok {
		t.Fatal("recovered runner not tracked")
	}
	if r.Phase != reconcile.PhaseIdle {
		t.Fatalf("recovered phase = %s, want idle", r.Phase)
	}
}

func TestRecoverRemovesStaleContainers(t *testing.T) {
	c, fake := testController(t)
	fake.listResult = []container.Summary{
		{
			ID:     "cid-dead",
			State:  "exited",
			Labels: map[string]string{"io.github-runner-autoscaler.managed": "true", "io.github-runner-autoscaler.instance": "test-instance", "io.github-runner-autoscaler.runner-name": "runner-dead"},
		},
	}

	if err := c.recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fake.removed) != 1 || fake.removed[0] != "cid-dead" {
		t.Fatalf("stale container should be removed, got %v", fake.removed)
	}
}

func TestCreateRunnerFailureIsContained(t *testing.T) {
	c, _ := testController(t)
	// Make provisioning fail; Scale must not crash and must not leave the
	// tracker in a broken state.
	c.provision = &failingProvisioner{}

	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}
	if err := c.Scale(context.Background(), msg); err != nil {
		t.Fatalf("provisioning failure must be contained: %v", err)
	}
}

type failingProvisioner struct{ fakeProvisioner }

func (f *failingProvisioner) CreateRunner(context.Context, string, string, string) (string, error) {
	return "", errors.New("docker unavailable")
}

func listenerInitialMessageID() int { return -1 }
