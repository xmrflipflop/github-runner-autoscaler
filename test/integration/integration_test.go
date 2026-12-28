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
// default unix:///run/ci-docker/docker.sock) that can execute containers.
// When the daemon is unreachable, not rootless, or cannot run a probe
// container, each test is skipped with the actual cause. Release gates set
// INTEGRATION_REQUIRED=true, which turns every skip into a fatal failure so
// the suite can never report success without exercising the code paths.
//
// The default fixture image is a small local image built by the test harness
// that provides /home/runner/run.sh, matching the official runner image's
// entrypoint. Set INTEGRATION_RUNNER_IMAGE to override with a compatible
// image (for example the digest-pinned official runner image).
package integration

import (
	"context"
	"log/slog"
	"os"
	"strings"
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
	// The suite is only meaningful against a rootless daemon that can run
	// containers. When one is unavailable the test is skipped with the
	// actual cause, or fails when INTEGRATION_REQUIRED=true.
	requireRootlessDaemon(t, host)
	image := os.Getenv("INTEGRATION_RUNNER_IMAGE")
	if image == "" {
		image = fixtureImage
		ensureFixtureImage(t, host)
	}
	cfg := &config.Config{
		ControllerInst:           "integration-test",
		RunnerImage:              image,
		DockerHost:               host,
		RequireRootlessDocker:    true,
		RequireRunnerImageDigest: false,
		RunnerResourceLimitMode:  config.LimitModeAggregate,
		ShutdownTimeout:          10 * time.Second,
		LogLevel:                 "info",
		LogFormat:                "json",
	}
	return cfg, image
}

// integrationOwner is the scale set identity of the single-scale-set tests.
var integrationOwner = docker.Owner{LocalID: "integration", GitHubURL: "https://github.com/integration/test", Name: "docker-ci"}

// integrationRemoteID is the remote scale set identity of integrationOwner;
// containers are only created with a resolved identity.
const integrationRemoteID = 1

// newDaemon connects the shared provisioner to the daemon under test.
func newDaemon(t *testing.T, cfg *config.Config) *docker.Provisioner {
	t.Helper()
	ctx := context.Background()
	registry := security.NewSecretRegistry()
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	p, err := docker.NewProvisioner(ctx, cfg, registry, logger)
	if err != nil {
		// testEnv already verified a usable rootless daemon, so a failure
		// here means the daemon became unusable mid-run; fail loudly.
		t.Fatalf("docker daemon not available or not rootless at %s: %v", cfg.DockerHost, err)
	}
	t.Cleanup(p.Close)
	return p
}

// newProvisioner returns the scale set view used by the single-scale-set
// tests.
func newProvisioner(t *testing.T, cfg *config.Config) *docker.ScaleSetProvisioner {
	t.Helper()
	v := newDaemon(t, cfg).ForScaleSet(integrationOwner)
	v.SetScaleSetIdentity(integrationRemoteID, integrationOwner.Name)
	return v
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
			if s.Labels[docker.LabelLocalID] != integrationOwner.LocalID || s.Labels[docker.LabelGitHubURL] != integrationOwner.GitHubURL {
				t.Errorf("scale set ownership labels missing: %v", s.Labels)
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
	defer func() { _ = cl.Close() }()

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

// TestStrictModeResourceLimits exercises strict mode against the real
// daemon. Strict mode must either verify that the limits are effectively
// enforced inside a probe container (and then apply them to runners), or
// refuse to start naming the unenforced resource. Both outcomes are fail
// closed; any other error, a leaked probe container, or a runner without the
// limits fails the test. The branch taken is logged as evidence of what the
// daemon under test supports.
func TestStrictModeResourceLimits(t *testing.T) {
	cfg, _ := testEnv(t)
	cfg.RunnerResourceLimitMode = config.LimitModeStrict
	cfg.RunnerMemoryMiB = 512
	cfg.RunnerNanoCPUs = 500000000
	cfg.RunnerPIDsLimit = 128
	ctx := context.Background()

	cl, err := client.NewClientWithOpts(client.WithHost(cfg.DockerHost), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatalf("cannot connect to docker daemon: %v", err)
	}
	defer func() { _ = cl.Close() }()
	assertNoProbeLeft := func() {
		t.Helper()
		list, err := cl.ContainerList(ctx, container.ListOptions{All: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range list {
			for _, n := range c.Names {
				if strings.TrimPrefix(n, "/") == "autoscaler-strict-probe" {
					t.Fatalf("strict limit probe container %s was not removed", c.ID)
				}
			}
		}
	}

	registry := security.NewSecretRegistry()
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	p, err := docker.NewProvisioner(ctx, cfg, registry, logger)
	if err != nil {
		msg := err.Error()
		if !strings.Contains(msg, "not enforced") && !strings.Contains(msg, "mismatch") && !strings.Contains(msg, "requires daemon") {
			t.Fatalf("strict mode failed for a reason other than missing enforcement: %v", err)
		}
		assertNoProbeLeft()
		t.Logf("RESULT: daemon cannot enforce per-runner limits; strict mode refused to start as required: %v", err)
		return
	}
	defer p.Close()
	assertNoProbeLeft()
	t.Log("RESULT: daemon enforces per-runner limits; strict mode verified them inside the probe container")

	v := p.ForScaleSet(integrationOwner)
	v.SetScaleSetIdentity(integrationRemoteID, integrationOwner.Name)
	id, err := v.CreateRunner(ctx, "integration-runner-strict", "jit", "job-strict")
	if err != nil {
		t.Fatalf("CreateRunner: %v", err)
	}
	t.Cleanup(func() { _ = v.Remove(context.WithoutCancel(ctx), id) })
	insp, err := cl.ContainerInspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	hc := insp.HostConfig
	if hc.Memory != 512*1024*1024 || hc.NanoCPUs != 500000000 || hc.PidsLimit == nil || *hc.PidsLimit != 128 {
		t.Fatalf("runner limits not applied: memory=%d nanoCPUs=%d pids=%v", hc.Memory, hc.NanoCPUs, hc.PidsLimit)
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
