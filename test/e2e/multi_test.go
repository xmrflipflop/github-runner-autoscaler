//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/client"

	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/controller"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/docker"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/telemetry"
)

// multiScaleSet describes one scale set of a multi-scale-set harness.
type multiScaleSet struct {
	key        string // local scale set ID
	maxRunners int
	// second places the scale set in the second test repository when
	// E2E_SECOND_GITHUB_URL is configured (otherwise in the first one).
	second bool
	// broken gives the scale set an authentication profile with a wrong
	// installation ID: it never resolves, which simulates an isolated
	// scale set failure (authentication failure in one profile).
	broken bool
}

type multiOptions struct {
	name       string
	globalMax  int
	globalConc int
	scaleSets  []multiScaleSet
}

// newMultiHarness builds a controller configured through a versioned YAML
// configuration file (CONFIG_FILE), loaded by config.Load exactly like
// production, with infrastructure settings from the environment.
func newMultiHarness(t *testing.T, opts multiOptions) *harness {
	t.Helper()
	s := requireSettings(t)
	suffix := randomHex(4)
	instance := "e2e-" + suffix
	stateDir := t.TempDir()
	cfgDir := t.TempDir()

	var b strings.Builder
	fmt.Fprintf(&b, "version: 1\nglobal:\n  max_runners: %d\n  max_concurrent_provisioning: %d\n  scheduling: round-robin\n", opts.globalMax, opts.globalConc)
	fmt.Fprintf(&b, "defaults:\n  authentication: e2e-app\n  runner_group: Default\n  min_idle_runners: 0\n  registration_timeout: 5m\n  idle_timeout: 15m\n  max_lifetime: 1h\n")
	fmt.Fprintf(&b, "authentication:\n  e2e-app:\n    type: github-app\n    client_id: %q\n    installation_id: %s\n    private_key_file: %q\n",
		s.AppClientID, s.AppInstallationID, s.AppPrivateKeyFile)
	fmt.Fprintf(&b, "  e2e-broken:\n    type: github-app\n    client_id: %q\n    installation_id: 1\n    private_key_file: %q\n",
		s.AppClientID, s.AppPrivateKeyFile)
	fmt.Fprintf(&b, "scale_sets:\n")
	apis := map[string]*actionsAPI{}
	broken := map[string]bool{}
	for _, ss := range opts.scaleSets {
		url, api := s.GitHubURL, newActionsAPI(s)
		if ss.second && s.SecondGitHubURL != "" {
			url, api = s.SecondGitHubURL, newActionsAPIFor(s, s.SecondOwner, s.SecondRepo)
		}
		name := fmt.Sprintf("e2e-%s-%s-%s", opts.name, ss.key, suffix)
		fmt.Fprintf(&b, "  - id: %s\n    github_url: %s\n    name: %s\n    labels: [%s]\n    max_runners: %d\n", ss.key, url, name, name, ss.maxRunners)
		if ss.broken {
			fmt.Fprintf(&b, "    authentication: e2e-broken\n")
			broken[ss.key] = true
		}
		apis[ss.key] = api
	}
	path := filepath.Join(cfgDir, "config.yaml")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Env{
		"CONFIG_FILE":                 path,
		"CONTROLLER_INSTANCE_ID":      instance,
		"RUNNER_IMAGE":                s.RunnerImage,
		"DOCKER_HOST":                 s.DockerHost,
		"REQUIRE_ROOTLESS_DOCKER":     "true",
		"REQUIRE_RUNNER_IMAGE_DIGEST": "true",
		"ALLOW_PAT_AUTH":              "false",
		"SHUTDOWN_TIMEOUT":            "30s",
		"RUNNER_RESOURCE_LIMIT_MODE":  string(config.LimitModeAggregate),
		"LOG_LEVEL":                   "info",
		"LOG_FORMAT":                  "json",
		"STATE_DIR":                   stateDir,
	})
	if err != nil {
		t.Fatalf("E2E multi-scale-set configuration rejected by config.Load: %v", err)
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
	h := &harness{t: t, s: s, cfg: cfg, instance: instance, stateDir: stateDir, docker: dcli}
	h.addScaleSets(apis, broken)
	t.Cleanup(h.cleanup)
	for _, ss := range h.scaleSets {
		t.Logf("E2E multi harness: scale set %q -> %s (%s), healthy expected: %v", ss.id, ss.name, ss.url, ss.expectHealthy)
	}
	return h
}

// announceCrossRepository logs where the scale sets live. Without a second
// repository the tests run two scale sets in one repository; in required
// mode evaluateEnv already failed before this point.
func (h *harness) announceCrossRepository() {
	if h.s.SecondGitHubURL == "" {
		h.t.Logf("NOT EXECUTED: cross-repository validation: %s is not set; scale sets a and b are two scale sets in %s. "+
			"Every scenario below still runs with two independent scale sets, sessions and clients.", envSecondGitHubURL, h.s.GitHubURL)
		return
	}
	h.t.Logf("cross-repository validation: scale set a in %s, scale set b in %s", h.s.GitHubURL, h.s.SecondGitHubURL)
}

// recordCrossRepository verifies and records that jobs executed in both
// repositories. The CROSS-REPOSITORY marker line is copied into the
// workflow summary; in required mode a missing execution fails the test.
func (h *harness) recordCrossRepository(t *testing.T, test string, executedIn map[string]int) {
	t.Helper()
	first, second := executedIn[h.s.GitHubURL], 0
	if h.s.SecondGitHubURL != "" {
		second = executedIn[h.s.SecondGitHubURL]
	}
	if h.s.SecondGitHubURL != "" && first > 0 && second > 0 {
		t.Logf("CROSS-REPOSITORY VALIDATION: EXECUTED test=%s first=%s runs=%d second=%s runs=%d", test, h.s.GitHubURL, first, h.s.SecondGitHubURL, second)
		return
	}
	if h.s.RequireCrossRepo {
		t.Errorf("CROSS-REPOSITORY VALIDATION: FAILED test=%s: successful runs first=%d second=%d (%s=true requires jobs executed in both repositories)", test, first, second, envRequireCrossRepo)
		return
	}
	t.Logf("CROSS-REPOSITORY VALIDATION: NOT EXECUTED test=%s (successful runs first=%d second=%d)", test, first, second)
}

// metrics returns the running controller's metrics.
func (h *harness) metrics() *telemetry.Metrics {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctrl == nil {
		h.t.Fatal("harness: controller not running")
	}
	return h.ctrl.metrics
}

// manager returns the running controller's Manager.
func (h *harness) manager() *controller.Manager {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctrl == nil {
		h.t.Fatal("harness: controller not running")
	}
	return h.ctrl.mgr
}

// verifyRunnerScope checks that the runner executing a job belongs to the
// expected scale set: its container carries that scale set's ownership
// labels, and GitHub (queried with that scale set's scoped client) reports
// the runner registered to that scale set's remote ID.
func (h *harness) verifyRunnerScope(ss *harnessScaleSet, runnerName string) {
	t := h.t
	t.Helper()
	c, err := h.waitRunnerContainer(runnerName, time.Minute)
	if err != nil {
		t.Fatalf("runner %q: %v", runnerName, err)
	}
	cfg, _ := h.cfg.ScaleSet(ss.id)
	if got := c.Labels[docker.LabelLocalID]; got != ss.id {
		t.Errorf("runner %q container labelled for scale set %q, want %q", runnerName, got, ss.id)
	}
	if got := c.Labels[docker.LabelGitHubURL]; got != cfg.Scope.Key() {
		t.Errorf("runner %q container labelled for scope %q, want %q", runnerName, got, cfg.Scope.Key())
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ref, err := ss.admin.Inner().GetRunnerByName(ctx, runnerName)
	if err != nil {
		t.Fatalf("GitHub lookup of runner %q in %s: %v", runnerName, ss.url, err)
	}
	if ref == nil {
		t.Fatalf("runner %q executing a job of %s is not registered in that scope", runnerName, ss.url)
	}
	if ref.RunnerScaleSetID != ss.remote() {
		t.Errorf("runner %q is registered to scale set %d, want %d (%s)", runnerName, ref.RunnerScaleSetID, ss.remote(), ss.name)
	}
}

// TestMultiScaleSetLive validates multi-scale-set operation against real
// GitHub: one controller, one rootless daemon, three scale sets sharing a
// global limit of 3 runners:
//
//	a       max 3   (first test repository)
//	b       max 2   (second test repository when E2E_SECOND_GITHUB_URL is
//	                 set, otherwise a second scale set in the first one)
//	broken  max 1   (authentication profile with a wrong installation ID)
func TestMultiScaleSetLive(t *testing.T) {
	const check = "multi-scale-set live validation"
	h := newMultiHarness(t, multiOptions{
		name: "multi", globalMax: 3, globalConc: 3,
		scaleSets: []multiScaleSet{
			{key: "a", maxRunners: 3},
			{key: "b", maxRunners: 2, second: true},
			{key: "broken", maxRunners: 1, broken: true},
		},
	})
	h.announceCrossRepository()
	a, b := h.scaleSet("a"), h.scaleSet("b")
	executedIn := map[string]int{} // successful runs per repository URL
	h.startController()
	sampler := h.startSampler(2 * time.Second)
	defer sampler.Stop()

	t.Run("isolated scale set failure is degraded readiness", func(t *testing.T) {
		err := h.waitFor(2*time.Minute, pollInterval, "broken scale set to be reported", func(context.Context) (bool, error) {
			m := h.manager()
			health := m.ScaleSetHealth()
			return m.Degraded() && !health["broken"].Resolved && health["broken"].Error != "", nil
		})
		if err != nil {
			t.Fatal(err)
		}
		m := h.manager()
		for name, ok := range m.ReadinessDetails() {
			if !ok {
				t.Errorf("readiness detail %q is false: one failing scale set must not make the controller unready", name)
			}
		}
		t.Logf("broken scale set health: %+v", m.ScaleSetHealth()["broken"])
	})

	t.Run("simultaneous dispatch shares the global limit fairly", func(t *testing.T) {
		var runs []struct {
			ss *harnessScaleSet
			d  dispatched
		}
		for i := 0; i < 3; i++ {
			for _, ss := range []*harnessScaleSet{a, b} {
				runs = append(runs, struct {
					ss *harnessScaleSet
					d  dispatched
				}{ss, h.dispatchTo(ss, 45)})
			}
		}
		for _, r := range runs {
			h.requireRunConclusion(r.d, runCompleteTimeout, conclusionSuccess)
			executedIn[r.ss.url]++
			_, seenBy := sampler.byScaleSet()
			for _, j := range h.runJobs(r.d) {
				if !containsString(j.Labels, r.ss.name) {
					t.Errorf("job %q labels %v lack scale set label %q", j.Name, j.Labels, r.ss.name)
				}
				if j.RunnerName != "" && seenBy[j.RunnerName] != r.ss.id {
					t.Errorf("job of scale set %q ran on runner %q of scale set %q", r.ss.id, j.RunnerName, seenBy[j.RunnerName])
				}
			}
		}
	})

	t.Run("one scale set uses spare capacity while the other is idle", func(t *testing.T) {
		var ds []dispatched
		for i := 0; i < 3; i++ {
			ds = append(ds, h.dispatchTo(a, 90))
		}
		err := h.waitFor(jobActiveTimeout, 2*time.Second, "scale set a to hold 3 runners at once", func(context.Context) (bool, error) {
			maxBy, _ := sampler.byScaleSet()
			return maxBy["a"] >= 3, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range ds {
			h.requireRunConclusion(d, runCompleteTimeout, conclusionSuccess)
		}
	})

	t.Run("restart preserves active jobs of both scale sets", func(t *testing.T) {
		da, db := h.dispatchTo(a, 150), h.dispatchTo(b, 150)
		ja, err := h.waitJobActive(da, jobActiveTimeout)
		if err != nil {
			notExecuted(t, check, "no active job in scale set a: %v", err)
		}
		jb, err := h.waitJobActive(db, jobActiveTimeout)
		if err != nil {
			notExecuted(t, check, "no active job in scale set b: %v", err)
		}
		h.verifyRunnerScope(a, ja.RunnerName)
		h.verifyRunnerScope(b, jb.RunnerName)
		ca, _ := h.waitRunnerContainer(ja.RunnerName, time.Minute)
		cb, _ := h.waitRunnerContainer(jb.RunnerName, time.Minute)
		h.assertRunnerSecurity(check, ca.ID)
		h.assertRunnerSecurity(check, cb.ID)

		h.stopController()
		h.startController()
		for _, c := range []string{ca.ID, cb.ID} {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			insp, err := h.docker.ContainerInspect(ctx, c)
			cancel()
			if err != nil || insp.State == nil || !insp.State.Running {
				t.Fatalf("runner container %s did not survive the controller restart: %v", shortID(c), err)
			}
		}
		h.requireRunConclusion(da, runCompleteTimeout, conclusionSuccess)
		h.requireRunConclusion(db, runCompleteTimeout, conclusionSuccess)
		for _, d := range []struct {
			d    dispatched
			want string
		}{{da, ja.RunnerName}, {db, jb.RunnerName}} {
			for _, j := range h.runJobs(d.d) {
				if j.RunnerName != d.want {
					t.Errorf("run %d finished on runner %q, want the pre-restart runner %q", d.d.RunID, j.RunnerName, d.want)
				}
			}
		}
	})

	t.Run("cancellation releases capacity", func(t *testing.T) {
		d := h.dispatchTo(b, 900)
		job, err := h.waitJobActive(d, jobActiveTimeout)
		if err != nil {
			notExecuted(t, check, "no active job to cancel: %v", err)
		}
		c, err := h.waitRunnerContainer(job.RunnerName, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		err = d.api.cancelRun(ctx, d.RunID)
		cancel()
		if err != nil {
			t.Fatalf("cancelling run %d: %v", d.RunID, err)
		}
		if err := h.waitContainerGone(c.ID, cleanupTimeout); err != nil {
			t.Fatal(err)
		}
		err = h.waitFor(cleanupTimeout, pollInterval, "scale set b to hold no runner", func(context.Context) (bool, error) {
			return len(h.trackedRunnersOf("b")) == 0, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("runners return to zero and identities are cleaned up", func(t *testing.T) {
		err := h.waitFor(cleanupTimeout, pollInterval, "no managed runner containers", func(ctx context.Context) (bool, error) {
			list, err := h.managedContainers(ctx)
			return err == nil && len(list) == 0, err
		})
		if err != nil {
			t.Fatal(err)
		}
		_, seenBy := sampler.byScaleSet()
		for runner, local := range seenBy {
			ss := h.scaleSet(local)
			if err := h.waitFor(cleanupTimeout, pollInterval, "identity of "+runner+" to be gone", func(ctx context.Context) (bool, error) {
				ref, err := ss.admin.Inner().GetRunnerByName(ctx, runner)
				return err == nil && ref == nil, err
			}); err != nil {
				t.Error(err)
			}
		}
	})

	maxCount, samples, errs, _, lastErr := sampler.snapshot()
	maxBy, _ := sampler.byScaleSet()
	t.Logf("sampler: %d samples (%d errors, last %v); max concurrent: global %d, per scale set %v", samples, errs, lastErr, maxCount, maxBy)
	if samples == 0 {
		notExecuted(t, check, "the container sampler never succeeded: %v", lastErr)
	}
	if maxCount > 3 {
		t.Errorf("global limit 3 exceeded: %d runner containers existed at once", maxCount)
	}
	for id, limit := range map[string]int{"a": 3, "b": 2, "broken": 0} {
		if maxBy[id] > limit {
			t.Errorf("scale set %q limit %d exceeded: %d containers at once", id, limit, maxBy[id])
		}
	}
	if maxBy["b"] < 1 {
		t.Error("scale set b never received a runner")
	}
	h.recordCrossRepository(t, "TestMultiScaleSetLive", executedIn)
}
