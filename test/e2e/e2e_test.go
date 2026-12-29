//go:build e2e

// Package e2e contains end-to-end tests that run the real controller
// in-process against a DEDICATED test GitHub repository (GitHub App
// installation) and a rootless Docker daemon, dispatch real workflow jobs
// and assert on GitHub run results and on the runner containers.
//
// # Opt-in and prerequisite policy
//
// When NO E2E_* variable is set, every live test skips, so
// `go test -tags e2e ./...` stays harmless. As soon as any E2E_* variable is
// set (or E2E_REQUIRED=true), the suite is opted in: every missing or
// invalid prerequisite is a test FAILURE naming exactly what is missing, and
// no live test skips. A check that cannot run (for example because no runner
// became active) fails with "NOT EXECUTED: <reason>"; it is never reported
// as a pass.
//
// # Environment
//
//	E2E_REQUIRED                     true = opted in even if nothing else is set
//	E2E_GITHUB_URL                   test REPOSITORY URL, https://github.com/<owner>/<repo>
//	E2E_GITHUB_APP_CLIENT_ID         GitHub App client ID (test installation)
//	E2E_GITHUB_APP_INSTALLATION_ID   GitHub App installation ID on the test repository
//	E2E_GITHUB_APP_PRIVATE_KEY_FILE  PATH to the App private key PEM file
//	E2E_RUNNER_IMAGE                 digest-pinned ghcr.io/actions/actions-runner@sha256:...
//	E2E_DOCKER_HOST                  unix:// socket of a rootless daemon WITH networking
//	E2E_GITHUB_TOKEN                 token with actions:write on the test repository,
//	                                 used ONLY for workflow dispatch/cancel/status (REST)
//	E2E_WORKFLOW_FILE                optional, default e2e-job.yaml
//	E2E_WORKFLOW_REF                 optional, default main
//
// The test repository must contain examples/workflows/e2e-job.yaml as
// .github/workflows/<E2E_WORKFLOW_FILE> on <E2E_WORKFLOW_REF>. Every test
// creates its own uniquely named scale set (e2e-<test>-<random>) and
// controller instance ID, and deletes the scale set and any leftover managed
// containers afterwards. Never point this suite at production scale sets or
// shared infrastructure.
//
// Before a harness starts a controller it checks once per repository, App
// and installation that the Scale Set API answers (preflight_test.go): an
// installation that does not cover a test repository (HTTP 404) or
// mismatched App credentials (HTTP 401) fail every test immediately with a
// diagnosis instead of the controller's readiness timeout.
//
// # Running
//
//	make test-e2e      # go test -tags e2e -count=1 -timeout 60m ./test/e2e/...
//
// The opt-in CI workflow .github/workflows/e2e.yaml provides the rootless
// daemon (examples/rootless-dind init + docker services) and the variables.
//
// # Offline unit tests
//
// Pure helpers (environment policy, repository URL parsing, run matching,
// REST request construction against a local httptest server, /proc status
// and security evaluation) are covered by TestUnit* tests that need no E2E
// environment, no Docker and no GitHub:
//
//	go test -tags e2e -run TestUnit ./test/e2e/...
package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"

	"github.com/xmrflipflop/github-runner-autoscaler/internal/docker"
)

// TestDispatchAndJobCompletion dispatches one job to a fresh scale set and
// asserts that a managed runner container appears on E2E_DOCKER_HOST, that
// the job ran on exactly that provisioned runner, and that the run concludes
// successfully.
func TestDispatchAndJobCompletion(t *testing.T) {
	h := newHarness(t, harnessOptions{Name: "dispatch", MaxRunners: 2, MaxConcurrentProvisioning: 2})
	h.startController()

	smp := h.startSampler(2 * time.Second)
	defer smp.Stop()

	d := h.dispatch(30)
	h.requireRunConclusion(d, runCompleteTimeout, conclusionSuccess)
	smp.Stop()

	_, samples, _, seen, _ := smp.snapshot()
	if samples == 0 {
		t.Fatal("container sampler made no successful observation of the Docker daemon")
	}
	if len(seen) == 0 {
		t.Fatalf("no managed runner container was ever observed on %s for instance %q", h.cfg.DockerHost, h.instance)
	}
	jobs := h.runJobs(d)
	for _, j := range jobs {
		if j.RunnerName == "" {
			t.Errorf("job %q has no runner name", j.Name)
			continue
		}
		if _, ok := seen[j.RunnerName]; !ok {
			t.Errorf("job %q ran on runner %q, which is not one of the managed containers observed on the rootless daemon (%v)",
				j.Name, j.RunnerName, sortedKeys(seen))
		}
		if !containsString(j.Labels, h.scaleSetName) {
			t.Errorf("job %q labels %v do not include the scale set label %q", j.Name, j.Labels, h.scaleSetName)
		}
	}
}

// TestScaleToZero asserts that after a completed job (MIN_IDLE_RUNNERS=0)
// no managed containers remain on the daemon and the controller tracks no
// runner, and that it stays at zero across reconcile passes.
func TestScaleToZero(t *testing.T) {
	h := newHarness(t, harnessOptions{Name: "zero", MaxRunners: 2, MaxConcurrentProvisioning: 2})
	h.startController()

	d := h.dispatch(15)
	h.requireRunConclusion(d, runCompleteTimeout, conclusionSuccess)

	atZero := func(ctx context.Context) (bool, error) {
		list, err := h.managedContainers(ctx)
		if err != nil {
			return false, err
		}
		return len(list) == 0 && len(h.trackedRunners()) == 0, nil
	}
	if err := h.waitFor(5*time.Minute, pollInterval, "scale to zero (no managed containers, no tracked runners)", atZero); err != nil {
		h.logState()
		t.Fatal(err)
	}

	// Must remain at zero for longer than two reconcile intervals: no
	// re-provisioning without demand.
	deadline := time.Now().Add(75 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		ok, err := atZero(ctx)
		cancel()
		if err != nil {
			t.Fatalf("checking scale-to-zero stability: %v", err)
		}
		if !ok {
			h.logState()
			t.Fatal("runner capacity rose above zero without demand after scaling to zero")
		}
		if err := h.controllerFailure(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(pollInterval)
	}
}

// TestMaxConcurrency dispatches MAX_RUNNERS+2 jobs and asserts that the
// number of managed containers (any state) never exceeds MAX_RUNNERS, that
// the bound was actually reached (otherwise the check is NOT EXECUTED), that
// every job ran on its own provisioned runner and that all runs succeed.
func TestMaxConcurrency(t *testing.T) {
	const maxRunners = 2
	h := newHarness(t, harnessOptions{Name: "maxconc", MaxRunners: maxRunners, MaxConcurrentProvisioning: maxRunners})
	h.startController()

	smp := h.startSampler(2 * time.Second)
	defer smp.Stop()

	runs := make([]dispatched, 0, maxRunners+2)
	for range maxRunners + 2 {
		runs = append(runs, h.dispatch(60))
	}
	failed := false
	for _, d := range runs {
		run, err := h.waitRunCompleted(d, 30*time.Minute)
		switch {
		case err != nil:
			t.Errorf("run %d (%s): %v", d.RunID, d.HTMLURL, err)
			failed = true
		case run.Conclusion != conclusionSuccess:
			t.Errorf("run %d (%s) concluded %q, want success", d.RunID, d.HTMLURL, run.Conclusion)
			failed = true
		}
	}
	smp.Stop()

	maxSeen, samples, errs, seen, lastErr := smp.snapshot()
	t.Logf("sampler: %d samples, %d errors, max concurrent managed containers %d, %d distinct runners", samples, errs, maxSeen, len(seen))
	if errs > 0 {
		t.Errorf("container sampler had %d failed observations (last: %v); the concurrency bound may have been violated unobserved", errs, lastErr)
	}
	if maxSeen > maxRunners {
		t.Errorf("observed %d concurrent managed containers, exceeding MAX_RUNNERS=%d", maxSeen, maxRunners)
	}
	if maxSeen < maxRunners {
		notExecuted(t, "max concurrency bound", "the controller never ran MAX_RUNNERS=%d containers concurrently (max observed %d) with %d jobs queued, so the bound was not exercised",
			maxRunners, maxSeen, len(runs))
	}
	if failed {
		t.FailNow()
	}
	used := map[string]bool{}
	for _, d := range runs {
		for _, j := range h.runJobs(d) {
			if _, ok := seen[j.RunnerName]; !ok {
				t.Errorf("run %d job %q ran on runner %q, not observed as a managed container", d.RunID, j.Name, j.RunnerName)
			}
			if used[j.RunnerName] {
				t.Errorf("runner %q executed more than one job; runners must be ephemeral", j.RunnerName)
			}
			used[j.RunnerName] = true
		}
	}
}

// TestCancellationCleanup cancels a running job through the REST API and
// asserts that the run concludes "cancelled", that its runner container is
// removed and that capacity is released (with MAX_RUNNERS=1 a subsequent job
// can only run if the slot was freed).
func TestCancellationCleanup(t *testing.T) {
	const check = "cancellation + cleanup"
	h := newHarness(t, harnessOptions{Name: "cancel", MaxRunners: 1, MaxConcurrentProvisioning: 1})
	h.startController()

	d := h.dispatch(900)
	job, err := h.waitJobActive(d, jobActiveTimeout)
	if err != nil {
		notExecuted(t, check, "no active runner: the long job never started: %v", err)
	}
	c, err := h.waitRunnerContainer(job.RunnerName, time.Minute)
	if err != nil {
		t.Fatalf("job is running on runner %q but no managed container carries that runner name: %v", job.RunnerName, err)
	}
	t.Logf("job running on %q (container %s); cancelling run %d", job.RunnerName, shortID(c.ID), d.RunID)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	err = h.api.cancelRun(ctx, d.RunID)
	cancel()
	if err != nil {
		t.Fatalf("cancelling run %d: %v", d.RunID, err)
	}
	h.requireRunConclusion(d, 10*time.Minute, conclusionCancelled)

	if err := h.waitContainerGone(c.ID, cleanupTimeout); err != nil {
		h.logState()
		t.Fatalf("runner container of the cancelled job was not cleaned up: %v", err)
	}

	// Capacity released: the only slot must serve a new job.
	d2 := h.dispatch(10)
	h.requireRunConclusion(d2, runCompleteTimeout, conclusionSuccess)
}

// TestRestartDuringJob stops the controller while a job runs, asserts the
// runner container survives the shutdown, starts a new controller with the
// same state directory and instance ID, and asserts that it reuses the same
// scale set, the job completes successfully and the container is removed.
func TestRestartDuringJob(t *testing.T) {
	const check = "restart during job"
	h := newHarness(t, harnessOptions{Name: "restart", MaxRunners: 1, MaxConcurrentProvisioning: 1})
	first := h.startController()
	firstScaleSet := first.ctrl.ScaleSetID()

	d := h.dispatch(240)
	job, err := h.waitJobActive(d, jobActiveTimeout)
	if err != nil {
		notExecuted(t, check, "no active runner: the job never started: %v", err)
	}
	c, err := h.waitRunnerContainer(job.RunnerName, time.Minute)
	if err != nil {
		t.Fatalf("job is running on runner %q but no managed container carries that runner name: %v", job.RunnerName, err)
	}
	// Give the controller a moment to process the JobStarted message so the
	// persisted state reflects the running phase (recovery must also cope
	// without it, but this is the common production case).
	time.Sleep(15 * time.Second)

	t.Logf("stopping controller while job runs on %q (container %s)", job.RunnerName, shortID(c.ID))
	h.stopController()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	insp, err := h.docker.ContainerInspect(ctx, c.ID)
	cancel()
	if err != nil {
		t.Fatalf("runner container %s disappeared during controller shutdown: %v", shortID(c.ID), err)
	}
	if insp.State == nil || !insp.State.Running {
		t.Fatalf("runner container %s is not running after controller shutdown (state %+v); shutdown must preserve running jobs", shortID(c.ID), insp.State)
	}

	second := h.startController()
	if got := second.ctrl.ScaleSetID(); got != firstScaleSet {
		t.Errorf("restarted controller uses scale set %d, want the existing scale set %d (must be reused, never recreated)", got, firstScaleSet)
	}

	h.requireRunConclusion(d, runCompleteTimeout, conclusionSuccess)
	if err := h.waitContainerGone(c.ID, cleanupTimeout); err != nil {
		h.logState()
		t.Fatalf("runner container was not removed after the job completed under the restarted controller: %v", err)
	}
}

// TestStaleRunnerRecovery stops an idle runner's container behind the
// controller's back (MIN_IDLE_RUNNERS=1) and asserts that continuous
// reconciliation removes it and provisions a replacement idle runner.
func TestStaleRunnerRecovery(t *testing.T) {
	const check = "stale runner recovery"
	h := newHarness(t, harnessOptions{Name: "stale", MaxRunners: 1, MinIdleRunners: 1, MaxConcurrentProvisioning: 1})
	h.startController()

	runningManaged := func(ctx context.Context) ([]container.Summary, error) {
		list, err := h.managedContainers(ctx)
		if err != nil {
			return nil, err
		}
		var out []container.Summary
		for _, c := range list {
			if c.State == "running" {
				out = append(out, c)
			}
		}
		return out, nil
	}

	var idle container.Summary
	err := h.waitFor(jobActiveTimeout, pollInterval, "an idle runner container (MIN_IDLE_RUNNERS=1)", func(ctx context.Context) (bool, error) {
		list, err := runningManaged(ctx)
		if err != nil || len(list) == 0 {
			return false, err
		}
		idle = list[0]
		return true, nil
	})
	if err != nil {
		notExecuted(t, check, "no idle runner to kill: %v", err)
	}
	// Let the runner finish registering so the fault hits a steady-state
	// idle runner rather than one still starting.
	time.Sleep(20 * time.Second)

	t.Logf("stopping idle runner container %s (%s) behind the controller's back", shortID(idle.ID), idle.Labels[docker.LabelRunner])
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	timeout := 5
	err = h.docker.ContainerStop(ctx, idle.ID, container.StopOptions{Timeout: &timeout})
	cancel()
	if err != nil {
		t.Fatalf("stopping idle runner container: %v", err)
	}

	// The production reconcile interval is 30s; allow several passes.
	if err := h.waitContainerGone(idle.ID, 4*time.Minute); err != nil {
		h.logState()
		t.Fatalf("reconciliation did not reclaim the stopped runner container: %v", err)
	}
	// Unexpected termination must not leave the runner identity behind on
	// GitHub (checked before harness cleanup, which would hide a leak).
	if err := h.waitIdentityGone(idle.Labels[docker.LabelRunner], 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	t.Logf("RESULT: unexpectedly terminated runner %q removed and deregistered from GitHub", idle.Labels[docker.LabelRunner])
	var replacement container.Summary
	err = h.waitFor(8*time.Minute, pollInterval, "a replacement idle runner container", func(ctx context.Context) (bool, error) {
		list, err := runningManaged(ctx)
		if err != nil {
			return false, err
		}
		for _, c := range list {
			if c.ID != idle.ID {
				replacement = c
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		h.logState()
		t.Fatalf("no replacement idle runner after reclaiming the stale one: %v", err)
	}
	t.Logf("replacement idle runner %s (%s)", shortID(replacement.ID), replacement.Labels[docker.LabelRunner])
}

// TestRunnerSecurity execs into the runner container while a job runs and
// verifies the effective controls: uid 1001 (non-root), CapEff and CapBnd
// zero, NoNewPrivs 1 (for an exec'd process and for the runner's PID 1),
// and via inspect Privileged=false, CapAdd empty, CapDrop ALL,
// no-new-privileges and user 1001:123.
func TestRunnerSecurity(t *testing.T) {
	const check = "security inside the runner"
	h := newHarness(t, harnessOptions{Name: "security", MaxRunners: 1, MaxConcurrentProvisioning: 1})
	h.startController()

	d := h.dispatch(180)
	job, err := h.waitJobActive(d, jobActiveTimeout)
	if err != nil {
		notExecuted(t, check, "no active runner: %v", err)
	}
	c, err := h.waitRunnerContainer(job.RunnerName, time.Minute)
	if err != nil {
		notExecuted(t, check, "no managed container for active runner %q: %v", job.RunnerName, err)
	}

	h.assertRunnerSecurity(check, c.ID)

	h.requireRunConclusion(d, runCompleteTimeout, conclusionSuccess)
}

// assertRunnerSecurity verifies the effective security state of a running
// runner container from the Docker API and from inside the container
// (/proc/self/status and /proc/1/status).
func (h *harness) assertRunnerSecurity(check, containerID string) {
	t := h.t
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	insp, err := h.docker.ContainerInspect(ctx, containerID)
	if err != nil {
		t.Fatalf("inspecting runner container: %v", err)
	}
	if insp.State == nil || !insp.State.Running {
		notExecuted(t, check, "runner container %s is no longer running", shortID(containerID))
	}
	statuses := map[string]map[string]string{}
	for _, target := range []string{"/proc/self/status", "/proc/1/status"} {
		stdout, stderr, code, err := h.execInContainer(ctx, containerID, "cat", target)
		if err != nil || code != 0 {
			t.Fatalf("exec cat %s in runner container: exit %d, err %v, stderr %q", target, code, err, stderr)
		}
		st := parseProcStatus(stdout)
		statuses[target] = st
		t.Logf("%s: Uid=%q Gid=%q CapEff=%q CapBnd=%q NoNewPrivs=%q Seccomp=%q",
			target, st["Uid"], st["Gid"], st["CapEff"], st["CapBnd"], st["NoNewPrivs"], st["Seccomp"])
	}
	for _, v := range checkRunnerSecurity(insp, statuses["/proc/self/status"], statuses["/proc/1/status"]) {
		t.Errorf("security violation in runner container %s: %s", shortID(containerID), v)
	}
}

// logState logs the managed containers and tracked runners for diagnosis.
func (h *harness) logState() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	list, err := h.managedContainers(ctx)
	if err != nil {
		h.t.Logf("state: listing managed containers: %v", err)
	}
	for _, c := range list {
		h.t.Logf("state: container %s runner=%s state=%s status=%q", shortID(c.ID), c.Labels[docker.LabelRunner], c.State, c.Status)
	}
	for _, r := range h.trackedRunners() {
		h.t.Logf("state: tracked runner %s phase=%s container=%s job=%s", r.Name, r.Phase, shortID(r.ContainerID), r.JobID)
	}
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
