//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/controller"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/docker"
	gh "github.com/xmrflipflop/github-runner-autoscaler/internal/github"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/state"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/telemetry"
)

// Timeouts. They are deliberately generous: runner registration, GitHub job
// assignment and the 30s production reconcile interval all add latency.
const (
	// readyTimeout covers scale set registration, the first pull of the
	// runner image into the rootless daemon, recovery and session setup.
	readyTimeout       = 15 * time.Minute
	findRunTimeout     = 3 * time.Minute
	jobActiveTimeout   = 10 * time.Minute
	runCompleteTimeout = 20 * time.Minute
	cleanupTimeout     = 5 * time.Minute
	pollInterval       = 5 * time.Second
)

// harnessOptions sizes the controller under test.
type harnessOptions struct {
	// Name is a short tag embedded in the scale set name (lowercase, no
	// spaces) so leftovers in the test installation are attributable.
	Name                      string
	MaxRunners                int
	MinIdleRunners            int
	MaxConcurrentProvisioning int
	// RegistrationTimeout overrides RUNNER_REGISTRATION_TIMEOUT (default 5m).
	RegistrationTimeout string
	// RunnerImage overrides E2E_RUNNER_IMAGE (e.g. a local fixture image
	// that never connects to GitHub); it disables the digest requirement.
	RunnerImage string
}

// harness runs the real controller in-process against the dedicated test
// installation and the rootless daemon at E2E_DOCKER_HOST, wired exactly
// like cmd/github-runner-autoscaler (state.Open, security registry,
// docker.NewProvisioner, gh.New, controller.New, Run).
type harness struct {
	t            *testing.T
	s            e2eSettings
	api          *actionsAPI
	cfg          *config.Config
	scaleSetName string
	instance     string
	stateDir     string
	docker       *client.Client // test-side Docker client (inspection, exec, fault injection)
	admin        *gh.Client     // test-side GitHub client (runner status assertions, cleanup)

	mu         sync.Mutex
	runIDs     []int64
	scaleSetID int
	ctrl       *runningController
}

// runningController is one in-process controller instance.
type runningController struct {
	ctrl   *controller.Controller
	store  *state.Store
	prov   *docker.Provisioner
	cancel context.CancelFunc
	exited chan struct{}
	err    error // valid once exited is closed
	logw   *testLogWriter
}

// dispatched identifies one dispatched workflow run.
type dispatched struct {
	Marker  string
	RunID   int64
	HTMLURL string
}

// newHarness validates prerequisites (skipping when the suite is not opted
// in), builds a configuration through config.Load (the same validation path
// as production) with a unique scale set name and instance ID, and registers
// cleanup. Each test gets its own scale set, instance ID and state dir.
func newHarness(t *testing.T, opts harnessOptions) *harness {
	t.Helper()
	s := requireSettings(t)

	suffix := randomHex(4)
	name := fmt.Sprintf("e2e-%s-%s", opts.Name, suffix)
	instance := "e2e-" + suffix
	stateDir := t.TempDir()

	registrationTimeout := opts.RegistrationTimeout
	if registrationTimeout == "" {
		registrationTimeout = "5m"
	}
	runnerImage, requireDigest := s.RunnerImage, "true"
	if opts.RunnerImage != "" {
		runnerImage, requireDigest = opts.RunnerImage, "false"
	}
	cfg, err := config.Load(config.Env{
		"GITHUB_URL":                  s.GitHubURL,
		"GITHUB_APP_CLIENT_ID":        s.AppClientID,
		"GITHUB_APP_INSTALLATION_ID":  s.AppInstallationID,
		"GITHUB_APP_PRIVATE_KEY_FILE": s.AppPrivateKeyFile,
		"SCALESET_NAME":               name,
		"SCALESET_LABELS":             name,
		"RUNNER_GROUP":                "Default",
		"CONTROLLER_INSTANCE_ID":      instance,
		"MIN_IDLE_RUNNERS":            strconv.Itoa(opts.MinIdleRunners),
		"MAX_RUNNERS":                 strconv.Itoa(opts.MaxRunners),
		"MAX_CONCURRENT_PROVISIONING": strconv.Itoa(opts.MaxConcurrentProvisioning),
		"RUNNER_IMAGE":                runnerImage,
		"DOCKER_HOST":                 s.DockerHost,
		"REQUIRE_ROOTLESS_DOCKER":     "true",
		"REQUIRE_RUNNER_IMAGE_DIGEST": requireDigest,
		"ALLOW_PAT_AUTH":              "false",
		"RUNNER_REGISTRATION_TIMEOUT": registrationTimeout,
		"RUNNER_IDLE_TIMEOUT":         "15m",
		"RUNNER_MAX_LIFETIME":         "1h",
		"SHUTDOWN_TIMEOUT":            "30s",
		"RUNNER_RESOURCE_LIMIT_MODE":  string(config.LimitModeAggregate),
		"LOG_LEVEL":                   "info",
		"LOG_FORMAT":                  "json",
		"STATE_DIR":                   stateDir,
	})
	if err != nil {
		t.Fatalf("E2E controller configuration rejected by config.Load: %v", err)
	}

	dcli, err := client.NewClientWithOpts(client.WithHost(s.DockerHost), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatalf("%s: cannot create Docker client: %v", envDockerHost, err)
	}
	pingCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := dcli.Ping(pingCtx); err != nil {
		_ = dcli.Close()
		t.Fatalf("%s=%s: Docker daemon not reachable: %v", envDockerHost, s.DockerHost, err)
	}

	adminRegistry := security.NewSecretRegistry()
	adminRegistry.Add(s.Token)
	admin, err := gh.New(context.Background(), cfg, adminRegistry)
	if err != nil {
		_ = dcli.Close()
		t.Fatalf("cannot create GitHub Scale Set client for the test installation: %v", err)
	}

	h := &harness{
		t:            t,
		s:            s,
		api:          newActionsAPI(s),
		cfg:          cfg,
		scaleSetName: name,
		instance:     instance,
		stateDir:     stateDir,
		docker:       dcli,
		admin:        admin,
	}
	// Registered after t.TempDir, so it runs first (LIFO): the controller is
	// stopped before its state directory is removed.
	t.Cleanup(h.cleanup)
	t.Logf("E2E harness: scale set %q, instance %q, repository %s/%s", name, instance, s.Owner, s.Repo)
	return h
}

// startController starts a controller with the harness configuration and
// state directory and waits until it reports ready. Calling it again after
// stopController simulates a controller restart with the same state dir and
// instance ID.
func (h *harness) startController() *runningController {
	t := h.t
	t.Helper()
	h.mu.Lock()
	if h.ctrl != nil {
		h.mu.Unlock()
		t.Fatal("harness: controller already running")
	}
	h.mu.Unlock()

	registry := security.NewSecretRegistry()
	// Mirrors main.go; the token is registered as well so it can never
	// appear in controller logs.
	registry.Add(h.cfg.GitHubAppPrivateKey, h.cfg.PersonalAccessToken, h.s.Token)
	logw := &testLogWriter{t: t}
	logger := security.NewLogger(logw, registry, h.cfg.LogFormat, security.Level(h.cfg.LogLevel))

	store, err := state.Open(h.cfg.StateDir, h.cfg.ControllerInst)
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	ghClient, err := gh.New(context.Background(), h.cfg, registry)
	if err != nil {
		t.Fatalf("gh.New: %v", err)
	}
	preflightCtx, cancelPreflight := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancelPreflight()
	prov, err := docker.NewProvisioner(preflightCtx, h.cfg, registry, logger)
	if err != nil {
		t.Fatalf("docker.NewProvisioner (rootless daemon preflight at %s): %v", h.cfg.DockerHost, err)
	}
	ctrl := controller.New(h.cfg, ghClient, prov, store, registry, logger, telemetry.New())

	runCtx, cancel := context.WithCancel(context.Background())
	rc := &runningController{
		ctrl:   ctrl,
		store:  store,
		prov:   prov,
		cancel: cancel,
		exited: make(chan struct{}),
		logw:   logw,
	}
	go func() {
		rc.err = ctrl.Run(runCtx)
		close(rc.exited)
	}()
	h.mu.Lock()
	h.ctrl = rc
	h.mu.Unlock()

	deadline := time.NewTimer(readyTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for !ctrl.Ready() {
		select {
		case <-rc.exited:
			h.mu.Lock()
			h.ctrl = nil
			h.mu.Unlock()
			prov.Close()
			logw.close()
			t.Fatalf("controller exited before becoming ready: %v", rc.err)
		case <-deadline.C:
			h.stopController()
			t.Fatalf("controller not ready after %s", readyTimeout)
		case <-tick.C:
		}
	}
	h.mu.Lock()
	h.scaleSetID = ctrl.ScaleSetID()
	h.mu.Unlock()
	t.Logf("controller ready: scale set ID %d", ctrl.ScaleSetID())
	return rc
}

// stopController cancels the controller context and waits for Run to return
// (graceful drain included). Errors are reported, not fatal, so it is safe
// from cleanup.
func (h *harness) stopController() {
	t := h.t
	t.Helper()
	h.mu.Lock()
	rc := h.ctrl
	h.ctrl = nil
	h.mu.Unlock()
	if rc == nil {
		return
	}
	rc.cancel()
	wait := h.cfg.ShutdownTimeout + 90*time.Second
	select {
	case <-rc.exited:
		if rc.err != nil {
			t.Errorf("controller Run returned an error on shutdown: %v", rc.err)
		}
	case <-time.After(wait):
		t.Errorf("controller did not stop within %s", wait)
	}
	rc.prov.Close()
	rc.logw.close()
}

// controllerFailure reports an unexpected controller exit.
func (h *harness) controllerFailure() error {
	h.mu.Lock()
	rc := h.ctrl
	h.mu.Unlock()
	if rc == nil {
		return nil
	}
	select {
	case <-rc.exited:
		return fmt.Errorf("controller exited unexpectedly: %w", rc.err)
	default:
		return nil
	}
}

// trackedRunners returns the controller's persisted, non-failed runner
// records. Failed records hold neither a container nor capacity.
func (h *harness) trackedRunners() []state.RunnerRecord {
	h.mu.Lock()
	rc := h.ctrl
	h.mu.Unlock()
	if rc == nil {
		return nil
	}
	var out []state.RunnerRecord
	for _, r := range rc.store.Runners() {
		if r.Phase != state.PhaseFailed {
			out = append(out, r)
		}
	}
	return out
}

// permanentError aborts waitFor immediately.
type permanentError struct{ err error }

func (p permanentError) Error() string { return p.err.Error() }
func (p permanentError) Unwrap() error { return p.err }

func permanent(err error) error { return permanentError{err} }

// waitFor polls fn until it reports done, the timeout expires, fn returns a
// permanent error, or the controller exits unexpectedly. Ordinary errors are
// treated as transient (logged and retried).
func (h *harness) waitFor(timeout, interval time.Duration, what string, fn func(ctx context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var lastErr error
	for {
		if err := h.controllerFailure(); err != nil {
			return fmt.Errorf("waiting for %s: %w", what, err)
		}
		done, err := fn(ctx)
		var perm permanentError
		switch {
		case errors.As(err, &perm):
			return fmt.Errorf("waiting for %s: %w", what, perm.err)
		case err != nil:
			lastErr = err
			h.t.Logf("waiting for %s: transient error: %v", what, err)
		case done:
			return nil
		}
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("timed out after %s waiting for %s (last error: %w)", timeout, what, lastErr)
			}
			return fmt.Errorf("timed out after %s waiting for %s", timeout, what)
		case <-time.After(interval):
		}
	}
}

// dispatch triggers examples/workflows/e2e-job.yaml (installed in the test
// repository) targeting this harness's scale set and returns the run found
// by its unique marker.
func (h *harness) dispatch(sleepSeconds int) dispatched {
	t := h.t
	t.Helper()
	marker := "m" + randomHex(8)
	// Allow for clock skew between this host and GitHub; the unique marker
	// guarantees correctness even with a wide window.
	since := time.Now().Add(-5 * time.Minute)
	inputs := map[string]string{
		"runner_label":  h.scaleSetName,
		"marker":        marker,
		"sleep_seconds": strconv.Itoa(sleepSeconds),
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := h.api.dispatchWorkflow(ctx, h.s.WorkflowFile, h.s.WorkflowRef, inputs); err != nil {
		t.Fatalf("workflow dispatch failed (is %s present on ref %q of %s/%s, and does %s have actions:write?): %v",
			h.s.WorkflowFile, h.s.WorkflowRef, h.s.Owner, h.s.Repo, envGitHubToken, err)
	}

	var run *workflowRun
	err := h.waitFor(findRunTimeout, pollInterval, "workflow run with marker "+marker, func(ctx context.Context) (bool, error) {
		runs, err := h.api.listDispatchRuns(ctx, h.s.WorkflowFile, since)
		if err != nil {
			return false, err
		}
		r, err := matchRunByMarker(runs, marker)
		if err != nil {
			return false, permanent(err)
		}
		run = r
		return r != nil, nil
	})
	if err != nil {
		t.Fatalf("dispatched workflow run not found: %v", err)
	}
	h.mu.Lock()
	h.runIDs = append(h.runIDs, run.ID)
	h.mu.Unlock()
	t.Logf("dispatched run %d (%s) marker=%s sleep=%ds", run.ID, run.HTMLURL, marker, sleepSeconds)
	return dispatched{Marker: marker, RunID: run.ID, HTMLURL: run.HTMLURL}
}

// waitRunCompleted waits until the run reaches status "completed".
func (h *harness) waitRunCompleted(d dispatched, timeout time.Duration) (*workflowRun, error) {
	var run *workflowRun
	err := h.waitFor(timeout, 10*time.Second, fmt.Sprintf("run %d to complete", d.RunID), func(ctx context.Context) (bool, error) {
		r, err := h.api.getRun(ctx, d.RunID)
		if err != nil {
			return false, err
		}
		run = r
		return r.Status == statusCompleted, nil
	})
	return run, err
}

// requireRunConclusion waits for completion and asserts the conclusion.
func (h *harness) requireRunConclusion(d dispatched, timeout time.Duration, want string) *workflowRun {
	t := h.t
	t.Helper()
	run, err := h.waitRunCompleted(d, timeout)
	if err != nil {
		t.Fatalf("run %d (%s): %v", d.RunID, d.HTMLURL, err)
	}
	if run.Conclusion != want {
		t.Fatalf("run %d (%s) concluded %q, want %q", d.RunID, d.HTMLURL, run.Conclusion, want)
	}
	return run
}

// waitJobActive waits until a job of the run is in progress on a named
// runner. A run that completes first is a permanent error.
func (h *harness) waitJobActive(d dispatched, timeout time.Duration) (*workflowJob, error) {
	var job *workflowJob
	err := h.waitFor(timeout, pollInterval, fmt.Sprintf("a job of run %d to be in progress on a runner", d.RunID), func(ctx context.Context) (bool, error) {
		jobs, err := h.api.listJobs(ctx, d.RunID)
		if err != nil {
			return false, err
		}
		if j := activeJob(jobs); j != nil {
			job = j
			return true, nil
		}
		run, err := h.api.getRun(ctx, d.RunID)
		if err != nil {
			return false, err
		}
		if run.Status == statusCompleted {
			return false, permanent(fmt.Errorf("run completed (conclusion %q) before any job was observed in progress", run.Conclusion))
		}
		return false, nil
	})
	return job, err
}

// runJobs returns the jobs of a run.
func (h *harness) runJobs(d dispatched) []workflowJob {
	t := h.t
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	jobs, err := h.api.listJobs(ctx, d.RunID)
	if err != nil {
		t.Fatalf("listing jobs of run %d: %v", d.RunID, err)
	}
	if len(jobs) == 0 {
		t.Fatalf("run %d has no jobs", d.RunID)
	}
	return jobs
}

// managedContainers lists all containers (any state) carrying this
// harness's ownership labels on the rootless daemon.
func (h *harness) managedContainers(ctx context.Context) ([]container.Summary, error) {
	f := filters.NewArgs()
	f.Add("label", docker.LabelManaged+"=true")
	f.Add("label", docker.LabelInstance+"="+h.instance)
	return h.docker.ContainerList(ctx, container.ListOptions{All: true, Filters: f})
}

// waitRunnerContainer waits for the managed container of a runner name.
func (h *harness) waitRunnerContainer(runnerName string, timeout time.Duration) (container.Summary, error) {
	var found container.Summary
	err := h.waitFor(timeout, 2*time.Second, fmt.Sprintf("managed container for runner %q", runnerName), func(ctx context.Context) (bool, error) {
		list, err := h.managedContainers(ctx)
		if err != nil {
			return false, err
		}
		for _, c := range list {
			if c.Labels[docker.LabelRunner] == runnerName {
				found = c
				return true, nil
			}
		}
		return false, nil
	})
	return found, err
}

// waitContainerGone waits until the container no longer exists.
func (h *harness) waitContainerGone(id string, timeout time.Duration) error {
	return h.waitFor(timeout, pollInterval, fmt.Sprintf("container %s to be removed", shortID(id)), func(ctx context.Context) (bool, error) {
		_, err := h.docker.ContainerInspect(ctx, id)
		if cerrdefs.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
}

// execInContainer runs cmd inside a container as the container's configured
// user and returns stdout, stderr and the exit code.
func (h *harness) execInContainer(ctx context.Context, id string, cmd ...string) (string, string, int, error) {
	created, err := h.docker.ContainerExecCreate(ctx, id, container.ExecOptions{
		Cmd:          cmd,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return "", "", -1, fmt.Errorf("exec create: %w", err)
	}
	attach, err := h.docker.ContainerExecAttach(ctx, created.ID, container.ExecAttachOptions{})
	if err != nil {
		return "", "", -1, fmt.Errorf("exec attach: %w", err)
	}
	defer attach.Close()
	var stdout, stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, attach.Reader); err != nil {
		return stdout.String(), stderr.String(), -1, fmt.Errorf("exec read: %w", err)
	}
	insp, err := h.docker.ContainerExecInspect(ctx, created.ID)
	if err != nil {
		return stdout.String(), stderr.String(), -1, fmt.Errorf("exec inspect: %w", err)
	}
	return stdout.String(), stderr.String(), insp.ExitCode, nil
}

// cleanup cancels unfinished runs, stops the controller, removes leftover
// managed containers of this harness's instance, deregisters their runners
// and deletes the test scale set. Deleting the scale set is a test-fixture
// operation on the dedicated test installation; the controller itself never
// deletes scale sets.
func (h *harness) cleanup() {
	t := h.t
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()

	h.mu.Lock()
	runIDs := append([]int64(nil), h.runIDs...)
	h.mu.Unlock()
	for _, id := range runIDs {
		run, err := h.api.getRun(ctx, id)
		if err != nil {
			t.Logf("cleanup: cannot read run %d: %v", id, err)
			continue
		}
		if run.Status == statusCompleted {
			continue
		}
		if err := h.api.cancelRun(ctx, id); err != nil && !errors.Is(err, errRunNotCancellable) {
			t.Errorf("cleanup: cancelling run %d (%s): %v", id, run.HTMLURL, err)
		} else {
			t.Logf("cleanup: cancelled unfinished run %d", id)
		}
	}

	h.stopController()

	var runnerNames []string
	leftovers, err := h.managedContainers(ctx)
	if err != nil {
		t.Errorf("cleanup: listing managed containers for instance %q: %v", h.instance, err)
	}
	for _, c := range leftovers {
		if n := c.Labels[docker.LabelRunner]; n != "" {
			runnerNames = append(runnerNames, n)
		}
		if err := h.docker.ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
			t.Errorf("cleanup: removing leftover container %s: %v", shortID(c.ID), err)
		} else {
			t.Logf("cleanup: removed leftover managed container %s (%s, state %s)", shortID(c.ID), c.Labels[docker.LabelRunner], c.State)
		}
	}

	h.mu.Lock()
	id := h.scaleSetID
	h.mu.Unlock()
	if id == 0 {
		id = h.lookupScaleSetID(ctx)
	}
	if id != 0 {
		for _, name := range runnerNames {
			ref, err := h.admin.Inner().GetRunnerByName(ctx, name)
			if err != nil || ref == nil || ref.RunnerScaleSetID != id {
				continue
			}
			if err := h.admin.Inner().RemoveRunner(ctx, int64(ref.ID)); err != nil {
				t.Logf("cleanup: deregistering runner %q: %v", name, err)
			}
		}
		if err := h.admin.Inner().DeleteRunnerScaleSet(ctx, id); err != nil {
			t.Errorf("cleanup: deleting test scale set %q (ID %d): %v", h.scaleSetName, id, err)
		} else {
			t.Logf("cleanup: deleted test scale set %q (ID %d)", h.scaleSetName, id)
		}
	}
	_ = h.docker.Close()
}

// lookupScaleSetID finds the test scale set by name when the controller
// never reported it (for example a failed startup after registration).
func (h *harness) lookupScaleSetID(ctx context.Context) int {
	group, err := h.admin.Inner().GetRunnerGroupByName(ctx, h.cfg.RunnerGroup)
	if err != nil || group == nil {
		h.t.Logf("cleanup: cannot resolve runner group %q: %v", h.cfg.RunnerGroup, err)
		return 0
	}
	ss, err := h.admin.Inner().GetRunnerScaleSet(ctx, group.ID, h.scaleSetName)
	if err != nil {
		if !errors.Is(err, scaleset.NotFoundError) {
			h.t.Logf("cleanup: looking up scale set %q: %v", h.scaleSetName, err)
		}
		return 0
	}
	if ss == nil {
		return 0
	}
	return ss.ID
}

// containerSampler polls the managed container set in the background and
// records the maximum concurrent count and every runner name observed.
type containerSampler struct {
	mu      sync.Mutex
	max     int
	samples int
	errs    int
	lastErr error
	seen    map[string]string // runner name -> container ID

	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
}

func (h *harness) startSampler(interval time.Duration) *containerSampler {
	s := &containerSampler{seen: map[string]string{}, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			list, err := h.managedContainers(ctx)
			cancel()
			s.mu.Lock()
			if err != nil {
				s.errs++
				s.lastErr = err
			} else {
				s.samples++
				if len(list) > s.max {
					s.max = len(list)
				}
				for _, c := range list {
					if n := c.Labels[docker.LabelRunner]; n != "" {
						s.seen[n] = c.ID
					}
				}
			}
			s.mu.Unlock()
			select {
			case <-s.stop:
				return
			case <-tick.C:
			}
		}
	}()
	return s
}

// Stop ends sampling and waits for the sampler goroutine. Idempotent.
func (s *containerSampler) Stop() {
	s.stopOnce.Do(func() { close(s.stop) })
	<-s.done
}

func (s *containerSampler) snapshot() (maxCount, samples, errs int, seen map[string]string, lastErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen = make(map[string]string, len(s.seen))
	for k, v := range s.seen {
		seen[k] = v
	}
	return s.max, s.samples, s.errs, seen, s.lastErr
}

// notExecuted fails the test for a check that could not run. It is never a
// pass and never a skip.
func notExecuted(t *testing.T, check, format string, args ...any) {
	t.Helper()
	t.Fatalf("NOT EXECUTED: %s: %s", check, fmt.Sprintf(format, args...))
}

// testLogWriter forwards controller logs to the test log while the test is
// running and to stderr afterwards (t.Log after test completion panics).
type testLogWriter struct {
	t      *testing.T
	mu     sync.Mutex
	closed bool
}

func (w *testLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	line := strings.TrimRight(string(p), "\n")
	if w.closed {
		fmt.Fprintln(os.Stderr, "[controller, after test]", line)
	} else {
		w.t.Log("[controller]", line)
	}
	return len(p), nil
}

func (w *testLogWriter) close() {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
