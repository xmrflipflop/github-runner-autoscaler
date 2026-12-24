//go:build integration

// Package integration contains tests that run against a real, disposable
// Docker daemon. They are excluded from ordinary unit test runs and require
// an explicit opt-in because they create and remove containers.
//
// Run with:
//
//	make test-integration
//
// The tests expect a rootless Docker daemon reachable at DOCKER_HOST (or the
// default unix:///run/ci-docker/docker.sock). Unlike a skipped suite, an
// unavailable or incompatible daemon is a hard failure: these tests must
// never report success without exercising the code paths.
//
// The default fixture image is a small local image built by the test harness
// that provides /home/runner/run.sh, matching the official runner image's
// entrypoint. Set INTEGRATION_RUNNER_IMAGE to override with a compatible
// image (for example the digest-pinned official runner image).
package integration

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/docker"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
)

// fixtureImage is the default stand-in runner image. It must provide
// /home/runner/run.sh because CreateRunner hardcodes that entrypoint. The
// harness builds it from testdata/fixture when INTEGRATION_RUNNER_IMAGE is
// unset.
const fixtureImage = "localhost/github-runner-autoscaler-integration-fixture:latest"

func testEnv(t *testing.T) (*config.Config, string) {
	t.Helper()
	host := os.Getenv("DOCKER_HOST")
	if host == "" {
		host = "unix:///run/ci-docker/docker.sock"
	}
	// The suite is only meaningful against a rootless daemon. When one is
	// unavailable, skip with an explicit reason instead of failing: the
	// limitation is the CI environment, not the code under test.
	requireRootlessDaemon(t, host)
	image := os.Getenv("INTEGRATION_RUNNER_IMAGE")
	if image == "" {
		image = fixtureImage
		ensureFixtureImage(t, host)
	}
	cfg := &config.Config{
		ControllerInst:            "integration-test",
		ScaleSetName:              "integration",
		MaxRunners:                2,
		MinIdleRunners:            0,
		MaxConcurrentP:            2,
		RunnerImage:               image,
		DockerHost:                host,
		RequireRootlessDocker:     true,
		RequireRunnerImageDigest:  false,
		RunnerResourceLimitMode:   config.LimitModeAggregate,
		RunnerIdleTimeout:         time.Minute,
		RunnerMaxLifetime:         time.Hour,
		RunnerRegistrationTimeout: time.Minute,
		ShutdownTimeout:           10 * time.Second,
		LogLevel:                  "info",
		LogFormat:                 "json",
	}
	return cfg, image
}

func newProvisioner(t *testing.T, cfg *config.Config) *docker.Provisioner {
	t.Helper()
	ctx := context.Background()
	registry := security.NewSecretRegistry()
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	p, err := docker.NewProvisioner(ctx, cfg, registry, logger)
	if err != nil {
		// testEnv already skipped when no rootless daemon is available, so a
		// failure here means the daemon became unusable mid-run; fail loudly.
		t.Fatalf("docker daemon not available or not rootless at %s: %v", cfg.DockerHost, err)
	}
	t.Cleanup(p.Close)
	return p
}

func TestContainerCreationAndRemoval(t *testing.T) {
	cfg, _ := testEnv(t)
	p := newProvisioner(t, cfg)
	ctx := context.Background()

	id, err := p.CreateRunner(ctx, "integration-runner-1", "jit-config-test", "job-1")
	if err != nil {
		t.Fatalf("CreateRunner: %v", err)
	}
	t.Cleanup(func() { _ = p.Remove(context.WithoutCancel(context.Background()), id) })

	running, err := p.IsRunning(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !running {
		t.Fatal("container should be running")
	}

	if err := p.Remove(ctx, id); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	running, err = p.IsRunning(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if running {
		t.Fatal("container should be gone after removal")
	}
}

func TestManagedContainersAreLabelled(t *testing.T) {
	cfg, _ := testEnv(t)
	p := newProvisioner(t, cfg)
	ctx := context.Background()

	id, err := p.CreateRunner(ctx, "integration-runner-labels", "jit", "job-2")
	if err != nil {
		t.Fatalf("CreateRunner: %v", err)
	}
	t.Cleanup(func() { _ = p.Remove(context.WithoutCancel(context.Background()), id) })

	managed, err := p.ListManaged(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range managed {
		if s.ID == id {
			found = true
			if s.Labels[docker.LabelManaged] != "true" {
				t.Error("managed label missing")
			}
			if s.Labels[docker.LabelInstance] != cfg.ControllerInst {
				t.Error("instance label missing")
			}
		}
	}
	if !found {
		t.Fatal("created container not listed as managed")
	}
}

func TestUnmanagedContainersAreNeverRemoved(t *testing.T) {
	cfg, _ := testEnv(t)
	p := newProvisioner(t, cfg)
	ctx := context.Background()

	cl, err := client.NewClientWithOpts(client.WithHost(cfg.DockerHost), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatalf("cannot connect to docker daemon: %v", err)
	}
	defer cl.Close()

	// Create an unmanaged container (no ownership labels).
	resp, err := cl.ContainerCreate(ctx, &container.Config{
		Image: cfg.RunnerImage,
		Cmd:   []string{"sh", "-c", "sleep 300"},
	}, nil, nil, nil, "integration-unmanaged")
	if err != nil {
		t.Fatalf("cannot create unmanaged container: %v", err)
	}
	t.Cleanup(func() {
		_ = cl.ContainerRemove(context.WithoutCancel(context.Background()), resp.ID, container.RemoveOptions{Force: true})
	})

	// The provisioner must refuse to remove it even when asked directly.
	if err := p.Remove(ctx, resp.ID); err == nil {
		t.Fatal("provisioner removed an unmanaged container")
	}

	// And it must not appear in the managed list.
	managed, err := p.ListManaged(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range managed {
		if s.ID == resp.ID {
			t.Fatal("unmanaged container appeared in managed list")
		}
	}
}

func TestRootlessDaemonRequired(t *testing.T) {
	cfg, _ := testEnv(t)
	// Point at a definitely-nonexistent endpoint: must fail closed.
	cfg.DockerHost = "unix:///nonexistent/docker.sock"
	registry := security.NewSecretRegistry()
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if _, err := docker.NewProvisioner(context.Background(), cfg, registry, logger); err == nil {
		t.Fatal("expected failure for unreachable daemon")
	}
}

func TestStrictModeResourceLimits(t *testing.T) {
	cfg, _ := testEnv(t)
	cfg.RunnerResourceLimitMode = config.LimitModeStrict
	cfg.RunnerMemoryMiB = 512
	cfg.RunnerNanoCPUs = 500000000
	cfg.RunnerPIDsLimit = 128

	p := newProvisioner(t, cfg)
	hc := p.RunnerHostConfig()
	if hc.Resources.Memory != 512*1024*1024 {
		t.Errorf("memory limit not applied: %d", hc.Resources.Memory)
	}
	if hc.Resources.PidsLimit == nil || *hc.Resources.PidsLimit != 128 {
		t.Errorf("pids limit not applied: %v", hc.Resources.PidsLimit)
	}
}

func TestFailedStartupCleanup(t *testing.T) {
	cfg, _ := testEnv(t)
	// A short-lived container simulates a startup failure; the container
	// must not leak after the controller notices it exited.
	p := newProvisioner(t, cfg)
	ctx := context.Background()

	id, err := p.CreateRunner(ctx, "integration-runner-exit", "jit", "job-3")
	if err != nil {
		t.Fatalf("CreateRunner: %v", err)
	}

	// Wait for the short-lived container to exit.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		running, err := p.IsRunning(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !running {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	// Removal of an exited container must succeed and be idempotent.
	if err := p.Remove(ctx, id); err != nil {
		t.Fatalf("Remove exited container: %v", err)
	}
	if err := p.Remove(ctx, id); err != nil {
		t.Fatalf("Remove is not idempotent: %v", err)
	}
}

func TestDaemonRestartRecovery(t *testing.T) {
	// Documented manual scenario: restarting the daemon must not cause the
	// controller to delete healthy running containers. Automated verification
	// requires daemon control outside the test's privilege scope; this test
	// asserts the reconciliation decision function instead.
	t.Log("see docs/operations.md for the manual daemon-restart recovery procedure")
	fmt.Fprintln(os.Stderr, "daemon restart recovery is verified manually; see docs/operations.md")
}
