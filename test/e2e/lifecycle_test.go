//go:build e2e

package e2e

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/docker/docker/api/types/build"
	"github.com/docker/docker/api/types/container"

	"github.com/xmrflipflop/github-runner-autoscaler/internal/docker"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/state"
)

// Runner lifecycle regression tests against GitHub: readiness comes from
// GitHub's runner status (online/busy), never from identity existence or
// container state, and abandoned runner identities are deregistered.

// unconnectableImage is a local fixture whose /home/runner/run.sh never
// starts the runner: the controller generates a real JIT configuration
// (creating the runner identity on GitHub), but the container never
// connects. This is also what an expired JIT configuration looks like to
// the controller: an identity that never comes online.
const unconnectableImage = "localhost/gra-e2e-unconnectable:latest"

// buildUnconnectableImage builds unconnectableImage in the daemon under test.
func (h *harness) buildUnconnectableImage() {
	t := h.t
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, body := range map[string]string{
		"Dockerfile": "FROM docker.io/library/alpine:3.20\n" +
			"COPY run.sh /home/runner/run.sh\n" +
			"USER 1001:123\n" +
			"ENTRYPOINT [\"/home/runner/run.sh\"]\n",
		"run.sh": "#!/bin/sh\n# Never connects to GitHub.\nexec sleep infinity\n",
	} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	resp, err := h.docker.ImageBuild(ctx, &buf, build.ImageBuildOptions{Tags: []string{unconnectableImage}, PullParent: true, Remove: true})
	if err != nil {
		t.Fatalf("building %s: %v", unconnectableImage, err)
	}
	defer func() { _ = resp.Body.Close() }()
	dec := json.NewDecoder(resp.Body)
	for {
		var m struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("building %s: %v", unconnectableImage, err)
		}
		if m.Error != "" {
			t.Fatalf("building %s: %s", unconnectableImage, m.Error)
		}
	}
}

// trackedPhase returns the controller's persisted phase for a runner, or ""
// when it is not tracked.
func (h *harness) trackedPhase(name string) state.Phase {
	for _, r := range h.trackedRunners() {
		if r.Name == name {
			return r.Phase
		}
	}
	return ""
}

// firstRunningRunner waits for a running managed container and returns it.
func (h *harness) firstRunningRunner(timeout time.Duration, exclude string) (container.Summary, error) {
	var found container.Summary
	err := h.waitFor(timeout, 2*time.Second, "a running runner container", func(ctx context.Context) (bool, error) {
		list, err := h.managedContainers(ctx)
		if err != nil {
			return false, err
		}
		for _, c := range list {
			if c.State == "running" && c.ID != exclude {
				found = c
				return true, nil
			}
		}
		return false, nil
	})
	return found, err
}

// waitRunnerIdle waits until GitHub reports the runner online and not busy
// AND the controller tracks it as idle.
func (h *harness) waitRunnerIdle(name string, timeout time.Duration) error {
	return h.waitFor(timeout, pollInterval, fmt.Sprintf("runner %q online on GitHub and tracked idle", name), func(ctx context.Context) (bool, error) {
		st, err := h.admin.RunnerStatus(ctx, name)
		if err != nil {
			return false, err
		}
		return st.Ready() && h.trackedPhase(name) == state.PhaseIdle, nil
	})
}

// waitIdentityGone waits until GitHub no longer has a runner identity with
// this name. It is checked before harness cleanup (which deregisters
// leftovers itself and would hide a leak).
func (h *harness) waitIdentityGone(name string, timeout time.Duration) error {
	return h.waitFor(timeout, pollInterval, fmt.Sprintf("GitHub runner identity %q to be deregistered", name), func(ctx context.Context) (bool, error) {
		st, err := h.admin.RunnerStatus(ctx, name)
		if err != nil {
			return false, err
		}
		return !st.Exists, nil
	})
}

// TestUnconnectableRunnerIsNeverReady is the runtime regression test for
// treating runner identity existence as registration: the JIT identity
// exists on GitHub but its container cannot connect. The runner must never
// become idle; at RUNNER_REGISTRATION_TIMEOUT the container is removed and
// the identity deregistered (failed-registration cleanup).
func TestUnconnectableRunnerIsNeverReady(t *testing.T) {
	const check = "unconnectable runner is never ready"
	h := newHarness(t, harnessOptions{
		Name: "unconn", MaxRunners: 1, MinIdleRunners: 1, MaxConcurrentProvisioning: 1,
		RegistrationTimeout: "90s", RunnerImage: unconnectableImage,
	})
	h.buildUnconnectableImage()
	h.startController()

	c, err := h.firstRunningRunner(jobActiveTimeout, "")
	if err != nil {
		notExecuted(t, check, "no runner container: %v", err)
	}
	name := c.Labels[docker.LabelRunner]

	// The identity exists on GitHub (created by the JIT configuration) but
	// is not connected.
	err = h.waitFor(2*time.Minute, pollInterval, "the runner identity on GitHub", func(ctx context.Context) (bool, error) {
		st, err := h.admin.RunnerStatus(ctx, name)
		if err != nil {
			return false, err
		}
		if st.Online {
			return false, permanent(fmt.Errorf("fixture runner %q reported online; the fixture must never connect", name))
		}
		return st.Exists, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("RESULT: runner identity %q exists on GitHub and is offline", name)

	// Until the timeout, the runner is never schedulable idle.
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if p := h.trackedPhase(name); p != state.PhaseProvisioning {
			t.Fatalf("runner %q phase = %q while GitHub reports it offline, want provisioning", name, p)
		}
		time.Sleep(pollInterval)
	}
	t.Logf("RESULT: runner %q stayed provisioning (never idle) while its identity existed offline", name)

	if err := h.waitContainerGone(c.ID, 5*time.Minute); err != nil {
		h.logState()
		t.Fatalf("container of the never-connected runner was not removed at the registration timeout: %v", err)
	}
	if err := h.waitIdentityGone(name, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	t.Logf("RESULT: never-connected runner %q removed and its GitHub identity deregistered", name)
}

// TestRestartWithWarmIdleRunnerScalesToZero restarts the controller with a
// warm idle runner and no remaining demand: the runner is recovered as
// unknown, resolved to idle from GitHub's status, retired by scale-to-zero,
// and its identity deregistered. No replacement is provisioned.
func TestRestartWithWarmIdleRunnerScalesToZero(t *testing.T) {
	const check = "restart with a warm idle runner scales to zero"
	h := newHarness(t, harnessOptions{Name: "warm", MaxRunners: 1, MinIdleRunners: 1, MaxConcurrentProvisioning: 1})
	h.startController()

	c, err := h.firstRunningRunner(jobActiveTimeout, "")
	if err != nil {
		notExecuted(t, check, "no warm runner: %v", err)
	}
	name := c.Labels[docker.LabelRunner]
	if err := h.waitRunnerIdle(name, 8*time.Minute); err != nil {
		h.logState()
		notExecuted(t, check, "warm runner never became idle: %v", err)
	}

	h.stopController()
	h.cfg.ScaleSets[0].MinIdleRunners = 0 // no demand after the restart
	smp := h.startSampler(2 * time.Second)
	h.startController()

	if err := h.waitContainerGone(c.ID, 5*time.Minute); err != nil {
		h.logState()
		t.Fatalf("warm idle runner was not scaled to zero after the restart: %v", err)
	}
	if err := h.waitIdentityGone(name, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Minute) // a replacement would be provisioned within two reconcile passes
	smp.Stop()
	maxSeen, _, _, seen, _ := smp.snapshot()
	list, err := h.managedContainers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 || maxSeen > 1 {
		t.Fatalf("after scale-to-zero: %d containers remain, max %d seen (%v); want 0 and at most 1", len(list), maxSeen, seen)
	}
	t.Logf("RESULT: warm idle runner %q resolved after restart, scaled to zero and deregistered; no replacement", name)
}

// TestRestartDuringRegistration restarts the controller right after a
// runner container started, before it is confirmed. After the restart the
// same runner is adopted (no duplicate) and becomes idle once GitHub reports
// it online.
func TestRestartDuringRegistration(t *testing.T) {
	const check = "restart during registration"
	h := newHarness(t, harnessOptions{Name: "regrestart", MaxRunners: 1, MinIdleRunners: 1, MaxConcurrentProvisioning: 1})
	h.startController()

	c, err := h.firstRunningRunner(jobActiveTimeout, "")
	if err != nil {
		notExecuted(t, check, "no runner container: %v", err)
	}
	name := c.Labels[docker.LabelRunner]
	phase := h.trackedPhase(name)
	h.stopController()
	t.Logf("controller stopped with runner %q in phase %q", name, phase)

	smp := h.startSampler(2 * time.Second)
	h.startController()
	if err := h.waitRunnerIdle(name, 8*time.Minute); err != nil {
		h.logState()
		t.Fatalf("runner %q started before the restart did not become idle after it: %v", name, err)
	}
	smp.Stop()
	maxSeen, _, _, seen, _ := smp.snapshot()
	if maxSeen > 1 {
		t.Fatalf("max %d runner containers after the restart (%v), want 1 (the original adopted, no duplicate)", maxSeen, seen)
	}
	insp, err := h.docker.ContainerInspect(context.Background(), c.ID)
	if err != nil || !insp.State.Running {
		t.Fatalf("original container %s must still run (err=%v)", shortID(c.ID), err)
	}
	t.Logf("RESULT: runner %q (phase %q at restart) adopted and idle after the restart, no duplicate", name, phase)
}
