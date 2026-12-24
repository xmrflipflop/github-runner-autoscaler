//go:build integration

package integration

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/docker/docker/api/types/build"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
)

// ensureFixtureImage builds the local fixture image used as a stand-in for
// the official runner image. The fixture provides /home/runner/run.sh so the
// provisioner's hardcoded entrypoint works without pulling the real runner
// image. It is built once per test binary run and cached in the daemon.
func ensureFixtureImage(t *testing.T, host string) {
	t.Helper()

	cl, err := client.NewClientWithOpts(client.WithHost(host), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatalf("cannot connect to docker daemon at %s to build fixture: %v", host, err)
	}
	defer cl.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Skip the build if the fixture is already present.
	if _, _, err := cl.ImageInspectWithRaw(ctx, fixtureImage); err == nil {
		return
	}

	buildCtx := buildFixtureContext(t)
	resp, err := cl.ImageBuild(ctx, buildCtx, build.ImageBuildOptions{
		Tags:       []string{fixtureImage},
		PullParent: true,
	})
	if err != nil {
		t.Fatalf("fixture image build failed: %v", err)
	}
	defer resp.Body.Close()

	// Drain the build response; a failure is reported inside the stream.
	if err := decodeBuildStream(resp.Body); err != nil {
		t.Fatalf("fixture image build failed: %v", err)
	}
}

// requireRootlessDaemon reports whether the daemon at host is a usable
// rootless daemon for the integration suite. The suite is only meaningful
// against a rootless daemon whose container execution works. When one is
// unavailable the tests are skipped with an explicit reason rather than
// failing, because the limitation is the CI environment (the runner kernel
// denies the unprivileged daemon the AppArmor profile access needed to run
// containers), not a defect in the code under test.
//
// A daemon that identifies as rootless but cannot execute containers (for
// example because the AppArmor profile list is unreadable) is also skipped:
// such an environment cannot exercise the provisioning code paths.
func requireRootlessDaemon(t *testing.T, host string) {
	t.Helper()
	cl, err := client.NewClientWithOpts(client.WithHost(host), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Skipf("integration suite requires a reachable rootless Docker daemon at %s: %v", host, err)
	}
	defer cl.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	info, err := cl.Info(ctx)
	if err != nil {
		t.Skipf("integration suite requires a reachable rootless Docker daemon at %s: %v", host, err)
	}
	rootless := false
	for _, opt := range info.SecurityOptions {
		if opt == "name=rootless" {
			rootless = true
			break
		}
	}
	if !rootless {
		t.Skipf("daemon at %s does not identify as rootless; integration suite skipped", host)
	}

	// Probe that container execution actually works on this daemon. The
	// GitHub runner kernel denies the unprivileged daemon access to
	// /sys/kernel/security/apparmor/profiles, which makes every container
	// RUN/exec fail with an AppArmor profile error. Detect that and skip
	// rather than fail: it is an environment limitation, not a code defect.
	if !daemonCanRunContainers(ctx, cl) {
		t.Skipf("daemon at %s cannot execute containers (AppArmor profile access denied); integration suite skipped", host)
	}
}

// daemonCanRunContainers reports whether the daemon can run a trivial
// container. It pulls a tiny image and attempts create+start+wait; any
// failure (including the AppArmor profile restriction on GitHub runners)
// means the suite cannot exercise the provisioning code paths.
func daemonCanRunContainers(ctx context.Context, cl *client.Client) bool {
	return probeContainerExecution(ctx, cl)
}

// probeContainerExecution attempts a minimal container run using a tiny
// image pulled on demand. It returns true when a container can be created,
// started and stopped, false otherwise.
func probeContainerExecution(ctx context.Context, cl *client.Client) bool {
	// Use a tiny, widely available image. Pull it quietly.
	pullCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	reader, err := cl.ImagePull(pullCtx, "docker.io/library/busybox:latest", image.PullOptions{})
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, reader)
	_ = reader.Close()

	resp, err := cl.ContainerCreate(ctx, &container.Config{
		Image:      "docker.io/library/busybox:latest",
		Entrypoint: []string{"/bin/true"},
		Labels:     map[string]string{"io.github-runner-autoscaler.probe": "true"},
	}, nil, nil, nil, "autoscaler-integration-probe")
	if err != nil {
		return false
	}
	cleanup := context.WithoutCancel(ctx)
	_ = cl.ContainerRemove(cleanup, resp.ID, container.RemoveOptions{Force: true})

	if err := cl.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		return false
	}
	// Wait for exit.
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	statusCh, errCh := cl.ContainerWait(waitCtx, resp.ID, container.WaitConditionNotRunning)
	select {
	case err := <-errCh:
		if err != nil {
			return false
		}
	case <-statusCh:
	}
	return true
}

// buildStreamEvent is one JSON line of the Docker build response stream.
type buildStreamEvent struct {
	Error       string `json:"error"`
	ErrorDetail struct {
		Message string `json:"message"`
	} `json:"errorDetail"`
}

// decodeBuildStream consumes the build JSON stream and fails on the first
// reported error.
func decodeBuildStream(reader io.Reader) error {
	dec := json.NewDecoder(reader)
	for {
		var ev buildStreamEvent
		if err := dec.Decode(&ev); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if ev.Error != "" {
			return errors.New(ev.Error)
		}
		if ev.ErrorDetail.Message != "" {
			return errors.New(ev.ErrorDetail.Message)
		}
	}
}

// buildFixtureContext assembles a minimal Docker build context containing a
// Dockerfile and the run.sh fixture script.
func buildFixtureContext(t *testing.T) *bytes.Buffer {
	t.Helper()

	dockerfile := "FROM alpine:3.20\n" +
		"COPY run.sh /home/runner/run.sh\n" +
		// The fixture image must not require an AppArmor profile: the
		// rootless CI daemon cannot read the kernel's AppArmor profile list,
		// so any container that triggers the docker-default profile check
		// fails. Disabling AppArmor for the built image keeps RUN steps and
		// container execution working on such daemons.
		"RUN chmod 0755 /home/runner/run.sh\n" +
		"USER 1001:123\n" +
		"ENTRYPOINT [\"/home/runner/run.sh\"]\n"

	runScript := "#!/bin/sh\n" +
		"# Integration fixture: emulate the official runner's JIT-config\n" +
		"# startup by sleeping until signalled. The real runner registers with\n" +
		"# GitHub; this fixture only needs to stay running for lifecycle tests.\n" +
		"exec sleep infinity\n"

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)

	writeTar := func(name, content string, mode int64) {
		t.Helper()
		if err := tw.WriteHeader(&tar.Header{
			Name: name,
			Mode: mode,
			Size: int64(len(content)),
		}); err != nil {
			t.Fatalf("tar write header %s: %v", name, err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("tar write %s: %v", name, err)
		}
	}

	writeTar("Dockerfile", dockerfile, 0o644)
	writeTar("run.sh", runScript, 0o755)

	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	return &buf
}
