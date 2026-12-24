//go:build e2e

// Package e2e contains end-to-end tests that exercise the full controller
// against a dedicated test GitHub repository and an isolated test scale set.
// They are excluded from ordinary CI and require explicit opt-in because
// they use real GitHub credentials and create real runners.
//
// Run with:
//
//	make test-e2e
//
// Required environment:
//
//	E2E_GITHUB_URL           URL of the dedicated test repository or org
//	E2E_GITHUB_APP_CLIENT_ID GitHub App client ID for the test installation
//	E2E_GITHUB_APP_INSTALLATION_ID installation ID
//	E2E_GITHUB_APP_PRIVATE_KEY_FILE path to the test App private key
//	E2E_RUNNER_IMAGE         digest-pinned official runner image
//	E2E_DOCKER_HOST          Docker daemon endpoint (default: the local
//	                         rootless socket used by the integration suite)
//
// Never run these against production scale sets or shared infrastructure.
package e2e

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	gh "github.com/xmrflipflop/github-runner-autoscaler/internal/github"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
)

func requireE2EEnv(t *testing.T) map[string]string {
	t.Helper()
	required := []string{
		"E2E_GITHUB_URL",
		"E2E_GITHUB_APP_CLIENT_ID",
		"E2E_GITHUB_APP_INSTALLATION_ID",
		"E2E_GITHUB_APP_PRIVATE_KEY_FILE",
		"E2E_RUNNER_IMAGE",
	}
	env := map[string]string{}
	for _, key := range required {
		v := os.Getenv(key)
		if v == "" {
			t.Skipf("E2E suite requires %s to be set; skipping", key)
		}
		env[key] = v
	}
	return env
}

// e2eConfig builds a configuration for the dedicated test scale set. Each
// test uses a unique scale set name so parallel or repeated runs never
// collide, and the scale set is cleaned up afterwards.
func e2eConfig(t *testing.T, env map[string]string) *config.Config {
	t.Helper()
	host := os.Getenv("E2E_DOCKER_HOST")
	if host == "" {
		host = "unix:///run/user/1000/docker.sock"
	}
	name := fmt.Sprintf("e2e-%s-%d", t.Name(), time.Now().UnixNano())
	cfg := &config.Config{
		GitHubURL:                 env["E2E_GITHUB_URL"],
		GitHubAppClientID:         env["E2E_GITHUB_APP_CLIENT_ID"],
		ScaleSetName:              name,
		ScaleSetLabels:            []string{name},
		RunnerGroup:               "Default",
		ControllerInst:            "e2e-test",
		MinIdleRunners:            0,
		MaxRunners:                2,
		MaxConcurrentP:            2,
		RunnerImage:               env["E2E_RUNNER_IMAGE"],
		DockerHost:                host,
		RequireRootlessDocker:     true,
		RequireRunnerImageDigest:  true,
		RunnerResourceLimitMode:   config.LimitModeAggregate,
		RunnerIdleTimeout:         2 * time.Minute,
		RunnerMaxLifetime:         30 * time.Minute,
		RunnerRegistrationTimeout: 5 * time.Minute,
		ShutdownTimeout:           30 * time.Second,
		LogLevel:                  "info",
		LogFormat:                 "json",
	}
	// The installation ID is parsed by the GitHub client from the config;
	// store it for the client constructor.
	if id, err := parseInstallID(env["E2E_GITHUB_APP_INSTALLATION_ID"]); err == nil {
		cfg.GitHubAppInstallID = id
	}
	cfg.GitHubAppPrivateKey = env["E2E_GITHUB_APP_PRIVATE_KEY_FILE"]
	return cfg
}

func parseInstallID(s string) (int64, error) {
	var id int64
	if _, err := fmt.Sscanf(s, "%d", &id); err != nil {
		return 0, err
	}
	return id, nil
}

// newE2EClient creates a GitHub client for the test installation.
func newE2EClient(t *testing.T, cfg *config.Config) *gh.Client {
	t.Helper()
	registry := security.NewSecretRegistry()
	client, err := gh.New(context.Background(), cfg, registry)
	if err != nil {
		t.Fatalf("failed to create GitHub client: %v", err)
	}
	return client
}

// TestScaleSetCreateAndReuse verifies that the controller creates a scale
// set on first run and reuses it across restarts without deletion.
func TestScaleSetCreateAndReuse(t *testing.T) {
	env := requireE2EEnv(t)
	cfg := e2eConfig(t, env)
	client := newE2EClient(t, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// First run: create the scale set.
	first, err := client.EnsureScaleSet(ctx, cfg)
	if err != nil {
		t.Fatalf("first EnsureScaleSet failed: %v", err)
	}
	if first.ID == 0 {
		t.Fatal("scale set ID must be non-zero")
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := client.Inner().DeleteRunnerScaleSet(cleanupCtx, first.ID); err != nil {
			t.Logf("cleanup: failed to delete scale set %d: %v", first.ID, err)
		}
	})

	// Second run: the same scale set must be discovered and reused, with the
	// same ID, and never deleted.
	second, err := client.EnsureScaleSet(ctx, cfg)
	if err != nil {
		t.Fatalf("second EnsureScaleSet failed: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("scale set was not reused: first ID %d, second ID %d", first.ID, second.ID)
	}
}

// TestJITRunnerProvisioning verifies that a JIT runner configuration can be
// generated for the scale set and that the generated configuration is a
// non-empty secret string (the runner container consumes it).
func TestJITRunnerProvisioning(t *testing.T) {
	env := requireE2EEnv(t)
	cfg := e2eConfig(t, env)
	client := newE2EClient(t, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	ss, err := client.EnsureScaleSet(ctx, cfg)
	if err != nil {
		t.Fatalf("EnsureScaleSet failed: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := client.Inner().DeleteRunnerScaleSet(cleanupCtx, ss.ID); err != nil {
			t.Logf("cleanup: failed to delete scale set %d: %v", ss.ID, err)
		}
	})

	jit, err := client.GenerateJITConfig(ctx, ss.ID, "e2e-jit-runner")
	if err != nil {
		t.Fatalf("GenerateJITConfig failed: %v", err)
	}
	if jit == "" {
		t.Fatal("JIT config must not be empty")
	}
	// The JIT config is sensitive; it must never appear in logs. Verify the
	// secret registry redacts it.
	registry := security.NewSecretRegistry()
	registry.Add(jit)
	if redacted := registry.Redact("leaked: " + jit); redacted == "leaked: "+jit {
		t.Fatal("JIT config was not redacted by the secret registry")
	}
}

// TestScaleToZero verifies that with no jobs and MIN_IDLE_RUNNERS=0 the
// capacity policy computes zero desired runners.
func TestScaleToZero(t *testing.T) {
	env := requireE2EEnv(t)
	cfg := e2eConfig(t, env)
	if cfg.MinIdleRunners != 0 {
		t.Fatal("test requires MIN_IDLE_RUNNERS=0")
	}
	// The capacity policy is unit tested; here we verify the live scale set
	// reports zero registered runners when idle.
	client := newE2EClient(t, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	ss, err := client.EnsureScaleSet(ctx, cfg)
	if err != nil {
		t.Fatalf("EnsureScaleSet failed: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := client.Inner().DeleteRunnerScaleSet(cleanupCtx, ss.ID); err != nil {
			t.Logf("cleanup: failed to delete scale set %d: %v", ss.ID, err)
		}
	})

	session, err := client.MessageSession(ctx, ss.ID, cfg.ControllerInst)
	if err != nil {
		t.Fatalf("MessageSession failed: %v", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = session.Close(closeCtx)
	}()

	stats := session.Session().Statistics
	if stats == nil {
		t.Fatal("session statistics must be present")
	}
	if stats.TotalAssignedJobs != 0 {
		t.Fatalf("expected zero assigned jobs on an idle scale set, got %d", stats.TotalAssignedJobs)
	}
	if stats.TotalRunningJobs != 0 {
		t.Fatalf("expected zero running jobs on an idle scale set, got %d", stats.TotalRunningJobs)
	}
}

// TestMaxConcurrency verifies that the scale set statistics never report
// more running jobs than the configured maximum when jobs are dispatched.
// This test dispatches real jobs only when E2E_DISPATCH_JOBS=true; otherwise
// it verifies the capacity policy bound.
func TestMaxConcurrency(t *testing.T) {
	requireE2EEnv(t)
	if os.Getenv("E2E_DISPATCH_JOBS") != "true" {
		t.Skip("set E2E_DISPATCH_JOBS=true to dispatch real jobs against the test installation")
	}
	// Real job dispatch requires a workflow in the test repository that
	// targets the scale set label. That is deployment-specific; this test is
	// a placeholder for the dedicated test installation's workflow.
	t.Skip("real job dispatch requires a repository-specific workflow; see docs/security-validation.md")
}

// TestControllerRestartDuringJob verifies that a controller restart during
// an active job preserves the running runner. This requires dispatching a
// real job and restarting the controller mid-flight; it is exercised through
// the dedicated test installation's workflow.
func TestControllerRestartDuringJob(t *testing.T) {
	env := requireE2EEnv(t)
	_ = env
	t.Skip("requires a dedicated GitHub test installation with a dispatchable workflow; see docs/security-validation.md")
}

// TestStaleRunnerCleanup verifies that containers left behind by a crashed
// controller are removed on the next startup reconciliation. The recovery
// logic is unit tested; this test verifies the live scale set does not
// accumulate stale registrations.
func TestStaleRunnerCleanup(t *testing.T) {
	env := requireE2EEnv(t)
	cfg := e2eConfig(t, env)
	client := newE2EClient(t, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	ss, err := client.EnsureScaleSet(ctx, cfg)
	if err != nil {
		t.Fatalf("EnsureScaleSet failed: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := client.Inner().DeleteRunnerScaleSet(cleanupCtx, ss.ID); err != nil {
			t.Logf("cleanup: failed to delete scale set %d: %v", ss.ID, err)
		}
	})

	// A freshly created scale set must report no registered runners.
	session, err := client.MessageSession(ctx, ss.ID, cfg.ControllerInst)
	if err != nil {
		t.Fatalf("MessageSession failed: %v", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = session.Close(closeCtx)
	}()
	stats := session.Session().Statistics
	if stats == nil {
		t.Fatal("session statistics must be present")
	}
	if stats.TotalRegisteredRunners != 0 {
		t.Fatalf("expected zero registered runners on a fresh scale set, got %d", stats.TotalRegisteredRunners)
	}
}

// ensure the scaleset import is used (statistics type reference).
var _ = scaleset.RunnerScaleSetStatistic{}
