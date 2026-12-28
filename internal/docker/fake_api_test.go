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
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
)

// fakeAPI is an in-memory dockerAPI recording the calls made against it.
type fakeAPI struct {
	info         system.Info
	serverAPI    string
	serverMinAPI string
	clientAPI    string
	calls        []string
	imagePresent bool
	pulled       bool
	startErr     error
	exitCode     int64
	probeStdout  string
	createdCfg   *container.Config
	createdHC    *container.HostConfig
	createErr    error
	removed      []string
	// existing containers by ID (Inspect and List)
	existing map[string]map[string]string
}

func (f *fakeAPI) Info(context.Context) (system.Info, error) { return f.info, nil }
func (f *fakeAPI) ServerVersion(context.Context) (types.Version, error) {
	return types.Version{APIVersion: f.serverAPI, MinAPIVersion: f.serverMinAPI}, nil
}
func (f *fakeAPI) ClientVersion() string { return f.clientAPI }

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
	if f.createErr != nil {
		return container.CreateResponse{}, f.createErr
	}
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

func (f *fakeAPI) ContainerInspect(_ context.Context, id string) (container.InspectResponse, error) {
	if labels, ok := f.existing[id]; ok {
		return container.InspectResponse{
			ContainerJSONBase: &container.ContainerJSONBase{ID: id, State: &container.State{Status: "running", Running: true}},
			Config:            &container.Config{Labels: labels},
		}, nil
	}
	return container.InspectResponse{}, fmt.Errorf("no such container: %w", errdefs.ErrNotFound)
}

// ContainerList applies the label filters the provisioner sends, like the
// daemon does.
func (f *fakeAPI) ContainerList(_ context.Context, opts container.ListOptions) ([]container.Summary, error) {
	var out []container.Summary
	for id, labels := range f.existing {
		match := true
		for _, kv := range opts.Filters.Get("label") {
			k, v, _ := strings.Cut(kv, "=")
			if labels[k] != v {
				match = false
			}
		}
		if match {
			out = append(out, container.Summary{ID: id, State: "running", Labels: labels})
		}
	}
	return out, nil
}

func (f *fakeAPI) Close() error { return nil }

func strictConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := testConfig(t)
	cfg.RunnerResourceLimitMode = config.LimitModeStrict
	cfg.RunnerMemoryMiB = 512
	cfg.RunnerNanoCPUs = 500_000_000
	cfg.RunnerPIDsLimit = 128
	return cfg
}

// enforcedV2 is the probe output of a daemon that applies the strictConfig
// limits: 512 MiB without swap, 0.5 CPU (50000us per 100000us period),
// 128 PIDs.
const enforcedV2 = "cgroup=v2\nmemory=536870912\nswap=0\ncpu=50000 100000\npids=128\n"

func TestStrictProbeAcceptsEnforcedLimits(t *testing.T) {
	api := &fakeAPI{imagePresent: true, probeStdout: enforcedV2}
	p := newTestProvisioner(strictConfig(t))
	p.client = api
	if err := p.verifyStrictLimits(context.Background()); err != nil {
		t.Fatalf("enforced limits rejected: %v", err)
	}
	// The probe runs the runner image with the exact runner HostConfig, as
	// the unprivileged runner user, and is never a managed runner.
	if api.createdCfg.User != runnerUser || api.createdCfg.Labels[LabelManaged] != "false" {
		t.Fatalf("probe identity wrong: user=%q labels=%v", api.createdCfg.User, api.createdCfg.Labels)
	}
	if api.createdHC.Memory != 512*1024*1024 || len(api.createdHC.CapDrop) != 1 || api.createdHC.CapDrop[0] != "ALL" {
		t.Fatalf("probe must use the hardened runner HostConfig, got %+v", api.createdHC)
	}
	if got := strings.Join(api.calls, ","); got != "image-inspect,create,start,wait,logs,remove" {
		t.Fatalf("probe call sequence = %s", got)
	}
}

// TestStrictProbeDetectsUnenforcedLimits is the regression test for strict
// mode trusting the HostConfig echoed by the daemon: a daemon that records
// the limits but does not apply them (no cgroup delegation) must be
// rejected, naming the specific resource.
func TestStrictProbeDetectsUnenforcedLimits(t *testing.T) {
	const wantSwapUnenforced = "swap limit not enforced"
	cases := map[string]struct {
		out  string
		want string
	}{
		"memory unlimited":       {"cgroup=v2\nmemory=max\nswap=0\ncpu=50000 100000\npids=128\n", "memory limit not enforced"},
		"memory mismatch":        {"cgroup=v2\nmemory=1073741824\nswap=0\ncpu=50000 100000\npids=128\n", "memory limit mismatch"},
		"swap unlimited":         {"cgroup=v2\nmemory=536870912\nswap=max\ncpu=50000 100000\npids=128\n", wantSwapUnenforced},
		"swap allowed":           {"cgroup=v2\nmemory=536870912\nswap=536870912\ncpu=50000 100000\npids=128\n", wantSwapUnenforced},
		"swap controller absent": {"cgroup=v2\nmemory=536870912\ncpu=50000 100000\npids=128\n", wantSwapUnenforced},
		"cpu unlimited":          {"cgroup=v2\nmemory=536870912\nswap=0\ncpu=max 100000\npids=128\n", "CPU limit not enforced"},
		"cpu mismatch":           {"cgroup=v2\nmemory=536870912\nswap=0\ncpu=100000 100000\npids=128\n", "CPU limit mismatch"},
		"pids unlimited":         {"cgroup=v2\nmemory=536870912\nswap=0\ncpu=50000 100000\npids=max\n", "PIDs limit not enforced"},
		"pids controller absent": {"cgroup=v2\nmemory=536870912\nswap=0\ncpu=50000 100000\n", "PIDs limit not enforced"},
		"no cgroup information":  {"", "no cgroup information"},
		"v1 cpu unlimited":       {"cgroup=v1\nmemory=536870912\nmemsw=536870912\ncpu=-1 100000\npids=128\n", "CPU limit not enforced"},
		"v1 swap allowed":        {"cgroup=v1\nmemory=536870912\nmemsw=1073741824\ncpu=50000 100000\npids=128\n", wantSwapUnenforced},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			api := &fakeAPI{imagePresent: true, probeStdout: tc.out}
			p := newTestProvisioner(strictConfig(t))
			p.client = api
			err := p.verifyStrictLimits(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
			if len(api.removed) != 1 {
				t.Fatal("probe container must be removed after a failed verification")
			}
		})
	}
}

func TestStrictProbeAcceptsCgroupV1(t *testing.T) {
	api := &fakeAPI{imagePresent: true, probeStdout: "cgroup=v1\nmemory=536870912\nmemsw=536870912\ncpu=50000 100000\npids=128\n"}
	p := newTestProvisioner(strictConfig(t))
	p.client = api
	if err := p.verifyStrictLimits(context.Background()); err != nil {
		t.Fatalf("enforced v1 limits rejected: %v", err)
	}
}

func TestStrictProbePullsMissingImage(t *testing.T) {
	api := &fakeAPI{imagePresent: false, probeStdout: enforcedV2}
	p := newTestProvisioner(strictConfig(t))
	p.client = api
	if err := p.verifyStrictLimits(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !api.pulled || api.calls[0] != "image-inspect" || api.calls[1] != "image-pull" {
		t.Fatalf("probe image must be ensured before the probe is created, calls = %v", api.calls)
	}
}

func TestStrictProbeReportsNonZeroExit(t *testing.T) {
	api := &fakeAPI{imagePresent: true, exitCode: 126}
	p := newTestProvisioner(strictConfig(t))
	p.client = api
	err := p.verifyStrictLimits(context.Background())
	if err == nil || !strings.Contains(err.Error(), "exited with status 126") {
		t.Fatalf("error = %v, want the probe exit status", err)
	}
}

func TestStrictProbeReportsStartFailure(t *testing.T) {
	api := &fakeAPI{imagePresent: true, startErr: errors.New("cgroup controller unavailable")}
	p := newTestProvisioner(strictConfig(t))
	p.client = api
	err := p.verifyStrictLimits(context.Background())
	if err == nil || !strings.Contains(err.Error(), "cannot start probe container") || !strings.Contains(err.Error(), "cgroup controller unavailable") {
		t.Fatalf("error = %v, want the start failure cause", err)
	}
	if len(api.removed) != 1 {
		t.Fatal("probe container must be removed after a start failure")
	}
}

// TestCreateRunnerStartFailureReturnsContainerID is the regression test for
// ambiguous provisioning failures: a created-but-unstarted container must be
// reported by ID so the controller tracks and removes it with confirmation.
// The previous implementation returned an empty ID after a best-effort
// cleanup whose failure was ignored, leaking the container.
func TestCreateRunnerStartFailureReturnsContainerID(t *testing.T) {
	api := &fakeAPI{imagePresent: true, startErr: errors.New("start failed")}
	p := newTestProvisioner(testConfig(t))
	p.client = api
	view := p.ForScaleSet(Owner{LocalID: localA, GitHubURL: urlA, Name: "ci"})
	view.SetScaleSetIdentity(7, "ci")
	id, err := view.CreateRunner(context.Background(), "runner-x", "jit-secret", "")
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

func TestAggregateModeRequiresNoProbe(t *testing.T) {
	p := newTestProvisioner(testConfig(t))
	hc := p.RunnerHostConfig()
	if hc.Memory != 0 || hc.NanoCPUs != 0 || hc.PidsLimit != nil {
		t.Fatalf("aggregate mode must not request per-runner limits, got %+v", hc.Resources)
	}
	// With no per-runner limits requested there is nothing to enforce: an
	// unlimited probe result is acceptable.
	if err := checkEffectiveLimits(hc.Resources, "cgroup=v2\nmemory=max\ncpu=max 100000\npids=max\n"); err != nil {
		t.Fatalf("aggregate mode must not require per-runner enforcement: %v", err)
	}
}

// TestVerifyDaemonAcceptsNewerDaemon is the regression test for the API
// version check: it compared the daemon's maximum API version (1.56 on
// Docker 29.9) against the supported ceiling and refused every current
// daemon, including the pinned rootless DinD image. The negotiated version
// is what the controller actually speaks.
func TestVerifyDaemonAcceptsNewerDaemon(t *testing.T) {
	const (
		sdkAPI      = "1.51" // highest version the pinned SDK speaks
		tooOldAPI   = "1.23"
		docker29API = "1.56"
	)
	rootless := system.Info{SecurityOptions: []string{"name=rootless"}}
	cases := map[string]struct {
		api     *fakeAPI
		wantErr string
	}{
		"docker 29 daemon negotiates down": {&fakeAPI{info: rootless, serverAPI: docker29API, serverMinAPI: "1.40", clientAPI: sdkAPI}, ""},
		"older daemon negotiated":          {&fakeAPI{info: rootless, serverAPI: "1.45", serverMinAPI: minAPIVersion, clientAPI: "1.45"}, ""},
		"daemon too old":                   {&fakeAPI{info: rootless, serverAPI: tooOldAPI, serverMinAPI: "1.12", clientAPI: tooOldAPI}, "outside the supported range"},
		"daemon drops client version":      {&fakeAPI{info: rootless, serverAPI: "1.60", serverMinAPI: "1.53", clientAPI: sdkAPI}, "requires API version 1.53"},
		"not rootless":                     {&fakeAPI{serverAPI: docker29API, serverMinAPI: "1.40", clientAPI: sdkAPI}, "does not identify as rootless"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := newTestProvisioner(testConfig(t))
			p.client = tc.api
			err := p.verifyDaemon(context.Background())
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("verifyDaemon: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}
