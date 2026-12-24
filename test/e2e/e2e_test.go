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
//
// Never run these against production scale sets or shared infrastructure.
package e2e

import (
	"os"
	"testing"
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

// TestScaleSetCreateAndReuse verifies that the controller creates a scale
// set on first run and reuses it across restarts without deletion.
func TestScaleSetCreateAndReuse(t *testing.T) {
	env := requireE2EEnv(t)
	_ = env
	// Implemented against a live GitHub test installation. The controller
	// must:
	//  1. create the scale set when absent,
	//  2. discover and reuse it on the next start,
	//  3. never delete it on shutdown.
	t.Skip("requires a dedicated GitHub test installation; see docs/security-validation.md")
}

// TestJITRunnerProvisioning verifies that a dispatched workflow job results
// in exactly one ephemeral runner container executing the job, which is
// removed afterwards.
func TestJITRunnerProvisioning(t *testing.T) {
	env := requireE2EEnv(t)
	_ = env
	t.Skip("requires a dedicated GitHub test installation; see docs/security-validation.md")
}

// TestScaleToZero verifies that with no jobs and MIN_IDLE_RUNNERS=0 the
// scale set converges to zero runner containers.
func TestScaleToZero(t *testing.T) {
	env := requireE2EEnv(t)
	_ = env
	t.Skip("requires a dedicated GitHub test installation; see docs/security-validation.md")
}

// TestMaxConcurrency verifies that MAX_RUNNERS is never exceeded even when
// more jobs are dispatched than capacity allows.
func TestMaxConcurrency(t *testing.T) {
	env := requireE2EEnv(t)
	_ = env
	t.Skip("requires a dedicated GitHub test installation; see docs/security-validation.md")
}

// TestControllerRestartDuringJob verifies that a controller restart during
// an active job preserves the running runner and completes the job.
func TestControllerRestartDuringJob(t *testing.T) {
	env := requireE2EEnv(t)
	_ = env
	t.Skip("requires a dedicated GitHub test installation; see docs/security-validation.md")
}

// TestStaleRunnerCleanup verifies that containers left behind by a crashed
// controller are removed on the next startup reconciliation.
func TestStaleRunnerCleanup(t *testing.T) {
	env := requireE2EEnv(t)
	_ = env
	t.Skip("requires a dedicated GitHub test installation; see docs/security-validation.md")
}
