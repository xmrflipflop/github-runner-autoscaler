//go:build integration

package integration

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/build"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
	"github.com/xmrflipflop/github-runner-autoscaler/test/integration/probe"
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
	defer func() { _ = cl.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Skip the build if the fixture is already present.
	_, err = cl.ImageInspect(ctx, fixtureImage)
	if err == nil {
		return
	}
	if !errdefs.IsNotFound(err) {
		t.Fatalf("cannot inspect fixture image %s: %v", fixtureImage, err)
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
	if err := decodeMessageStream(resp.Body); err != nil {
		t.Fatalf("fixture image build failed: %v", err)
	}
}

// probeImage is the tiny image the container-execution probe runs.
const probeImage = "docker.io/library/busybox:latest"

// integrationRequired reports whether INTEGRATION_REQUIRED demands that the
// suite execute. Release gates set it so that an unusable environment fails
// the run instead of producing a green result made of skips. An unparsable
// value fails closed.
func integrationRequired(t *testing.T) bool {
	t.Helper()
	v := os.Getenv("INTEGRATION_REQUIRED")
	if v == "" {
		return false
	}
	required, err := strconv.ParseBool(v)
	if err != nil {
		t.Fatalf("INTEGRATION_REQUIRED=%q is not a boolean: %v", v, err)
	}
	return required
}

// skipOrFail is the only way a test in this suite may skip. In required
// mode (INTEGRATION_REQUIRED=true) every skip becomes a fatal failure that
// carries the actual reason.
func skipOrFail(t *testing.T, format string, args ...any) {
	t.Helper()
	if integrationRequired(t) {
		t.Fatalf("INTEGRATION_REQUIRED=true, refusing to skip: "+format, args...)
	}
	t.Skipf(format, args...)
}

// requireRootlessDaemon ensures the daemon at host is a reachable rootless
// daemon that can actually execute containers; the suite is only
// meaningful against such a daemon. Each failure mode is reported with its
// real cause: unreachable daemon, daemon not rootless, or the specific
// probe stage that failed (image pull, create, start, wait or non-zero
// exit). Only errors whose text matches an AppArmor profile-access failure
// are labelled as AppArmor. Outside required mode the suite is skipped with
// that reason; with INTEGRATION_REQUIRED=true it fails.
func requireRootlessDaemon(t *testing.T, host string) {
	t.Helper()
	cl, err := client.NewClientWithOpts(client.WithHost(host), client.WithAPIVersionNegotiation())
	if err != nil {
		skipOrFail(t, "cannot create Docker client for %s: %v", host, err)
	}
	defer func() { _ = cl.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	info, err := cl.Info(ctx)
	if err != nil {
		skipOrFail(t, "Docker daemon at %s is unreachable: %v", host, err)
	}
	if !slices.Contains(info.SecurityOptions, "name=rootless") {
		skipOrFail(t, "Docker daemon at %s does not identify as rootless (security options: %v)", host, info.SecurityOptions)
	}

	name := fmt.Sprintf("autoscaler-integration-probe-%d", time.Now().UnixNano())
	if err := probe.Run(ctx, dockerProbeOps{cl: cl}, probeImage, name); err != nil {
		skipOrFail(t, "Docker daemon at %s: %s", host, probe.Describe(err))
	}
}

// dockerProbeOps implements probe.Ops against a Docker daemon.
type dockerProbeOps struct {
	cl *client.Client
}

func (o dockerProbeOps) Pull(ctx context.Context, ref string) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	reader, err := o.cl.ImagePull(ctx, ref, image.PullOptions{})
	if err != nil {
		return err
	}
	defer reader.Close()
	// Pull failures (unknown manifest, rate limits) are reported inside the
	// progress stream, not as an API error.
	return decodeMessageStream(reader)
}

func (o dockerProbeOps) Create(ctx context.Context, ref, name string) (string, error) {
	resp, err := o.cl.ContainerCreate(ctx, &container.Config{
		Image:      ref,
		Entrypoint: []string{"/bin/true"},
		Labels:     map[string]string{"io.github-runner-autoscaler.probe": "true"},
	}, nil, nil, nil, name)
	if err != nil {
		return "", err
	}
	return resp.ID, nil
}

func (o dockerProbeOps) Start(ctx context.Context, id string) error {
	return o.cl.ContainerStart(ctx, id, container.StartOptions{})
}

func (o dockerProbeOps) Wait(ctx context.Context, id string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	statusCh, errCh := o.cl.ContainerWait(ctx, id, container.WaitConditionNotRunning)
	select {
	case err := <-errCh:
		return 0, err
	case st := <-statusCh:
		if st.Error != nil && st.Error.Message != "" {
			return st.StatusCode, errors.New(st.Error.Message)
		}
		return st.StatusCode, nil
	}
}

func (o dockerProbeOps) Remove(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err := o.cl.ContainerRemove(ctx, id, container.RemoveOptions{Force: true})
	if errdefs.IsNotFound(err) {
		// Already gone: removal is confirmed.
		return nil
	}
	return err
}

// streamEvent is one JSON line of a Docker build or pull response stream.
type streamEvent struct {
	Error       string `json:"error"`
	ErrorDetail struct {
		Message string `json:"message"`
	} `json:"errorDetail"`
}

// decodeMessageStream consumes a build or pull JSON stream and fails on the
// first reported error.
func decodeMessageStream(reader io.Reader) error {
	dec := json.NewDecoder(reader)
	for {
		var ev streamEvent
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
		// The RUN step executes a container on the daemon under test, so a
		// daemon that cannot run containers fails here as well; that case
		// is reported earlier, with its real cause, by
		// requireRootlessDaemon's probe.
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
