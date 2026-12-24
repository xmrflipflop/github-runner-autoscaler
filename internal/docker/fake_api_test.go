package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/system"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// fakeAPI is an in-memory dockerAPI recording the calls made against it.
type fakeAPI struct {
	calls        []string
	imagePresent bool
	pulled       bool
	startErr     error
	exitCode     int64
	probeStdout  string
	createdCfg   *container.Config
	createdHC    *container.HostConfig
	removed      []string
}

func (f *fakeAPI) Info(context.Context) (system.Info, error) { return system.Info{}, nil }
func (f *fakeAPI) ServerVersion(context.Context) (types.Version, error) {
	return types.Version{APIVersion: "1.51"}, nil
}

func (f *fakeAPI) ImageInspect(_ context.Context, _ string, _ ...client.ImageInspectOption) (image.InspectResponse, error) {
	f.calls = append(f.calls, "image-inspect")
	if f.imagePresent || f.pulled {
		return image.InspectResponse{}, nil
	}
	return image.InspectResponse{}, fmt.Errorf("no such image: %w", errdefs.ErrNotFound)
}

func (f *fakeAPI) ImagePull(context.Context, string, image.PullOptions) (io.ReadCloser, error) {
	f.calls = append(f.calls, "image-pull")
	f.pulled = true
	return io.NopCloser(strings.NewReader(`{"status":"ok"}`)), nil
}

func (f *fakeAPI) ContainerCreate(_ context.Context, cfg *container.Config, hc *container.HostConfig, _ *network.NetworkingConfig, _ *ocispec.Platform, _ string) (container.CreateResponse, error) {
	f.calls = append(f.calls, "create")
	f.createdCfg, f.createdHC = cfg, hc
	return container.CreateResponse{ID: "cid-0123456789abcdef"}, nil
}

func (f *fakeAPI) ContainerStart(context.Context, string, container.StartOptions) error {
	f.calls = append(f.calls, "start")
	return f.startErr
}

func (f *fakeAPI) ContainerWait(context.Context, string, container.WaitCondition) (<-chan container.WaitResponse, <-chan error) {
	f.calls = append(f.calls, "wait")
	ch := make(chan container.WaitResponse, 1)
	ch <- container.WaitResponse{StatusCode: f.exitCode}
	return ch, make(chan error)
}

func (f *fakeAPI) ContainerLogs(context.Context, string, container.LogsOptions) (io.ReadCloser, error) {
	f.calls = append(f.calls, "logs")
	var buf bytes.Buffer
	w := stdcopy.NewStdWriter(&buf, stdcopy.Stdout)
	_, _ = w.Write([]byte(f.probeStdout))
	return io.NopCloser(&buf), nil
}

func (f *fakeAPI) ContainerStop(context.Context, string, container.StopOptions) error {
	f.calls = append(f.calls, "stop")
	return nil
}

func (f *fakeAPI) ContainerRemove(_ context.Context, id string, _ container.RemoveOptions) error {
	f.calls = append(f.calls, "remove")
	f.removed = append(f.removed, id)
	return nil
}

func (f *fakeAPI) ContainerInspect(context.Context, string) (container.InspectResponse, error) {
	return container.InspectResponse{}, fmt.Errorf("no such container: %w", errdefs.ErrNotFound)
}

func (f *fakeAPI) ContainerList(context.Context, container.ListOptions) ([]container.Summary, error) {
	return nil, nil
}

func (f *fakeAPI) Close() error { return nil }

// TestCreateRunnerStartFailureReturnsContainerID is the regression test for
// ambiguous provisioning failures: a created-but-unstarted container must be
// reported by ID so the controller tracks and removes it with confirmation.
// The previous implementation returned an empty ID after a best-effort
// cleanup whose failure was ignored, leaking the container.
func TestCreateRunnerStartFailureReturnsContainerID(t *testing.T) {
	api := &fakeAPI{imagePresent: true, startErr: errors.New("start failed")}
	p := newTestProvisioner(testConfig(t))
	p.client = api
	id, err := p.CreateRunner(context.Background(), "runner-x", "jit-secret", "")
	if err == nil {
		t.Fatal("start failure must be reported")
	}
	if id != "cid-0123456789abcdef" {
		t.Fatalf("container ID = %q, want the created container's ID", id)
	}
	if strings.Contains(err.Error(), "jit-secret") {
		t.Fatal("JIT config leaked into the error")
	}
}
