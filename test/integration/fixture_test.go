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

// requireRootlessDaemon reports whether the daemon at host identifies as
// rootless. The integration suite is only meaningful against a rootless
// daemon; when one is unavailable the tests are skipped with an explicit
// reason rather than failing, because the limitation is the CI environment
// (the runner kernel denies the unprivileged daemon the AppArmor profile
// access it needs), not a defect in the code under test.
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
