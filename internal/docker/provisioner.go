// Package docker implements the hardened Docker runner provisioner. It
// communicates with a dedicated (rootless) Docker daemon over a private Unix
// socket or a verified mTLS endpoint and applies a strict security profile to
// every provisioned runner through the Docker API.
package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/system"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/docker/go-connections/nat"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
)

// Ownership label keys applied to every managed runner container.
const (
	LabelManaged      = "io.github-runner-autoscaler.managed"
	LabelInstance     = "io.github-runner-autoscaler.instance"
	LabelScaleSet     = "io.github-runner-autoscaler.scale-set-id"
	LabelScaleSetName = "io.github-runner-autoscaler.scale-set-name"
	LabelRunner       = "io.github-runner-autoscaler.runner-name"
	LabelJobID        = "io.github-runner-autoscaler.job-id"
)

// Supported range for the API version negotiated with the daemon. The Docker
// SDK pinned in go.mod speaks at most API 1.51; newer daemons (Docker 29.x
// reports 1.52+) negotiate down to it.
const (
	minAPIVersion = "1.24"
	maxAPIVersion = "1.52"
)

// RunnerEnvAllowlist documents the environment variables the official runner
// image requires. The provisioner constructs the runner environment from this
// allowlist plus the generated JIT config; nothing else is ever forwarded.
var RunnerEnvAllowlist = []string{
	"RUNNER_MANUALLY_TRAP_SIG",
	"ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT",
	"ACTIONS_RUNNER_INPUT_JITCONFIG",
	"ACTIONS_RUNNER_RETURN_VERSION_DEPRECATED_EXIT_CODE",
}

// dockerAPI is the subset of the Docker client used by the provisioner.
// *client.Client implements it; tests substitute a fake to exercise failure
// paths (partial creation, probe enforcement mismatches) without a daemon.
type dockerAPI interface {
	Info(ctx context.Context) (system.Info, error)
	ServerVersion(ctx context.Context) (types.Version, error)
	ClientVersion() string
	ImageInspect(ctx context.Context, imageID string, opts ...client.ImageInspectOption) (image.InspectResponse, error)
	ImagePull(ctx context.Context, ref string, options image.PullOptions) (io.ReadCloser, error)
	ContainerCreate(ctx context.Context, config *container.Config, hostConfig *container.HostConfig, networkingConfig *network.NetworkingConfig, platform *ocispec.Platform, containerName string) (container.CreateResponse, error)
	ContainerStart(ctx context.Context, containerID string, options container.StartOptions) error
	ContainerWait(ctx context.Context, containerID string, condition container.WaitCondition) (<-chan container.WaitResponse, <-chan error)
	ContainerLogs(ctx context.Context, containerID string, options container.LogsOptions) (io.ReadCloser, error)
	ContainerStop(ctx context.Context, containerID string, options container.StopOptions) error
	ContainerRemove(ctx context.Context, containerID string, options container.RemoveOptions) error
	ContainerInspect(ctx context.Context, containerID string) (container.InspectResponse, error)
	ContainerList(ctx context.Context, options container.ListOptions) ([]container.Summary, error)
	Close() error
}

// Provisioner creates, starts, inspects and removes hardened runner
// containers against a dedicated Docker daemon.
type Provisioner struct {
	client       dockerAPI
	cfg          *config.Config
	registry     *security.SecretRegistry
	logger       *slog.Logger
	instance     string
	scaleSetID   int
	scaleSetName string
}

// NewProvisioner connects to the configured Docker daemon, verifies it is
// usable and (by default) rootless, and returns a provisioner. It fails
// closed: an unavailable or incompatible daemon produces a clear error and
// never silently falls back to another endpoint.
func NewProvisioner(ctx context.Context, cfg *config.Config, registry *security.SecretRegistry, logger *slog.Logger) (*Provisioner, error) {
	cl, err := newDockerClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create Docker client for %s: %w", cfg.DockerHost, registry.RedactError(err))
	}

	p := &Provisioner{client: cl, cfg: cfg, registry: registry, logger: logger, instance: cfg.ControllerInst}

	if err := p.verifyDaemon(ctx); err != nil {
		_ = cl.Close()
		return nil, err
	}
	return p, nil
}

// newDockerClient builds a Docker API client for the configured host.
//
// Security policy: plaintext TCP is rejected. Remote endpoints must use
// mutual TLS with certificate authority and hostname verification,
// configured through DOCKER_TLS_VERIFY and DOCKER_CERT_PATH (or
// DOCKER_TLS_CERTDIR). Unix sockets and named pipes are accepted without TLS.
func newDockerClient(cfg *config.Config) (*client.Client, error) {
	u, err := url.Parse(cfg.DockerHost)
	if err != nil {
		return nil, fmt.Errorf("invalid DOCKER_HOST %q: %w", cfg.DockerHost, err)
	}
	switch u.Scheme {
	case "unix", "npipe":
		return client.NewClientWithOpts(client.WithHost(cfg.DockerHost), client.WithAPIVersionNegotiation())
	case "tcp", "tcp4", "tcp6", "tls":
		return newTLSClient(cfg)
	default:
		return nil, fmt.Errorf("unsupported DOCKER_HOST scheme %q", u.Scheme)
	}
}

// newTLSClient constructs a mutually-authenticated, verified TLS client.
// Verification is mandatory: without DOCKER_TLS_VERIFY=1 and a readable
// certificate directory the connection is refused rather than downgraded.
// WithTLSClientConfig loads the CA, client certificate and key and verifies
// the server certificate chain and hostname.
func newTLSClient(cfg *config.Config) (*client.Client, error) {
	if !strings.EqualFold(cfg.DockerTLSVerify, "1") && !strings.EqualFold(cfg.DockerTLSVerify, "true") {
		return nil, fmt.Errorf("remote Docker endpoint %s requires DOCKER_TLS_VERIFY=1 (mutual TLS with certificate verification)", cfg.DockerHost)
	}
	certDir := cfg.DockerCertPath
	if certDir == "" {
		return nil, fmt.Errorf("remote Docker endpoint %s requires DOCKER_CERT_PATH pointing at a directory with ca.pem, cert.pem and key.pem", cfg.DockerHost)
	}
	for _, f := range []string{"ca.pem", "cert.pem", "key.pem"} {
		// #nosec G304 -- certDir is operator-provided configuration; the
		// filenames are fixed. Reading them is the feature.
		if _, err := os.Stat(filepath.Join(certDir, f)); err != nil {
			return nil, fmt.Errorf("TLS certificate file %s is missing or unreadable: %w", filepath.Join(certDir, f), err)
		}
	}

	cl, err := client.NewClientWithOpts(
		client.WithHost(cfg.DockerHost),
		client.WithAPIVersionNegotiation(),
		client.WithTLSClientConfig(
			filepath.Join(certDir, "ca.pem"),
			filepath.Join(certDir, "cert.pem"),
			filepath.Join(certDir, "key.pem"),
		),
	)
	if err != nil {
		return nil, err
	}
	return cl, nil
}

// SetScaleSetIdentity records the active scale set so runner containers can
// carry the full ownership identity (instance + scale set) and deletion can
// validate it.
func (p *Provisioner) SetScaleSetIdentity(id int, name string) {
	p.scaleSetID = id
	p.scaleSetName = name
}

func (p *Provisioner) verifyDaemon(ctx context.Context) error {
	info, err := p.client.Info(ctx)
	if err != nil {
		return fmt.Errorf("docker daemon at %s is not reachable: %w", p.cfg.DockerHost, p.registry.RedactError(err))
	}

	if p.cfg.RequireRootlessDocker && !infoIsRootless(info) {
		return fmt.Errorf("daemon at %s does not identify as rootless; refusing to start (REQUIRE_ROOTLESS_DOCKER=true). See docs/threat-model.md before changing this", p.cfg.DockerHost)
	}

	version, err := p.client.ServerVersion(ctx)
	if err != nil {
		return fmt.Errorf("failed to query Docker API version: %w", p.registry.RedactError(err))
	}
	// The daemon's own API version is its maximum and is routinely newer
	// than this client (Docker 29.x reports 1.52+). What matters is the
	// version actually negotiated for this connection: the client downgrades
	// to the daemon's version when the daemon is older, and otherwise uses
	// its own maximum, which the daemon must still accept.
	if version.MinAPIVersion != "" && compareVersions(version.MinAPIVersion, maxAPIVersion) > 0 {
		return fmt.Errorf("docker daemon requires API version %s or newer, but this controller supports at most %s", version.MinAPIVersion, maxAPIVersion)
	}
	negotiated := p.client.ClientVersion()
	if !versionSupported(negotiated) {
		return fmt.Errorf("negotiated Docker API version %q is outside the supported range [%s, %s] (daemon supports %s-%s)", negotiated, minAPIVersion, maxAPIVersion, version.MinAPIVersion, version.APIVersion)
	}

	if p.cfg.RunnerResourceLimitMode == config.LimitModeStrict {
		if !info.SwapLimit {
			return errors.New("RUNNER_RESOURCE_LIMIT_MODE=strict requires daemon SwapLimit support for memory enforcement, but the daemon reports none")
		}
		if !info.CPUCfsPeriod || !info.CPUCfsQuota {
			return errors.New("RUNNER_RESOURCE_LIMIT_MODE=strict requires daemon CPU CFS quota support, but the daemon reports none")
		}
		if !info.PidsLimit {
			return errors.New("RUNNER_RESOURCE_LIMIT_MODE=strict requires daemon PidsLimit support, but the daemon reports none")
		}
	}

	p.logger.Info("connected to Docker daemon",
		slog.String("host", p.cfg.DockerHost),
		slog.Bool("rootless", infoIsRootless(info)),
		slog.String("api_version", negotiated),
		slog.String("daemon_api_version", version.APIVersion),
		slog.String("operating_system", info.OperatingSystem),
		slog.String("architecture", info.Architecture),
	)

	// Strict mode promises independently enforced memory, CPU and process
	// limits. Daemon capability flags alone do not prove enforcement: nested
	// rootless daemons may lack cgroup delegation. A disposable probe
	// container verifies the limits are actually applied before any runner is
	// provisioned.
	if p.cfg.RunnerResourceLimitMode == config.LimitModeStrict {
		if err := p.verifyStrictLimits(ctx); err != nil {
			return err
		}
	}
	return nil
}

// strictProbeName is the fixed name of the disposable strict-limit probe
// container. A fixed name means a probe leaked by a crashed controller makes
// the next probe fail loudly (name conflict) instead of accumulating.
const strictProbeName = "autoscaler-strict-probe"

// strictProbeScript prints the cgroup limits the probe container actually
// runs under, for both cgroup v2 (unified) and v1 hierarchies. Files that do
// not exist print nothing, which the parser reports as unenforced.
const strictProbeScript = `
if [ -f /sys/fs/cgroup/cgroup.controllers ]; then
  echo "cgroup=v2"
  [ -r /sys/fs/cgroup/memory.max ] && echo "memory=$(cat /sys/fs/cgroup/memory.max)"
  [ -r /sys/fs/cgroup/memory.swap.max ] && echo "swap=$(cat /sys/fs/cgroup/memory.swap.max)"
  [ -r /sys/fs/cgroup/cpu.max ] && echo "cpu=$(cat /sys/fs/cgroup/cpu.max)"
  [ -r /sys/fs/cgroup/pids.max ] && echo "pids=$(cat /sys/fs/cgroup/pids.max)"
else
  echo "cgroup=v1"
  [ -r /sys/fs/cgroup/memory/memory.limit_in_bytes ] && echo "memory=$(cat /sys/fs/cgroup/memory/memory.limit_in_bytes)"
  [ -r /sys/fs/cgroup/memory/memory.memsw.limit_in_bytes ] && echo "memsw=$(cat /sys/fs/cgroup/memory/memory.memsw.limit_in_bytes)"
  if [ -r /sys/fs/cgroup/cpu/cpu.cfs_quota_us ] && [ -r /sys/fs/cgroup/cpu/cpu.cfs_period_us ]; then
    echo "cpu=$(cat /sys/fs/cgroup/cpu/cpu.cfs_quota_us) $(cat /sys/fs/cgroup/cpu/cpu.cfs_period_us)"
  fi
  [ -r /sys/fs/cgroup/pids/pids.max ] && echo "pids=$(cat /sys/fs/cgroup/pids/pids.max)"
fi
exit 0
`

// verifyStrictLimits proves the daemon actually enforces the configured
// per-runner limits. Comparing the HostConfig echoed back by the daemon is
// not sufficient: a nested rootless daemon without cgroup delegation accepts
// and records the limits but cannot apply them. The probe therefore runs a
// disposable container from the runner image with the exact runner
// HostConfig and reads the cgroup values the kernel applies to it from inside
// the container. Any limit that is missing or differs fails closed, naming
// the unenforced resource.
//
// The probe image is ensured first so a missing image is reported as such
// rather than as an opaque create failure. The probe is labelled
// managed=false so reconciliation never adopts it, and it is always removed.
func (p *Provisioner) verifyStrictLimits(ctx context.Context) error {
	if err := p.EnsureImage(ctx); err != nil {
		return fmt.Errorf("strict resource limit probe: runner image unavailable: %w", err)
	}

	hc := p.RunnerHostConfig()
	// A private cgroup namespace makes the container's own cgroup the root
	// of /sys/fs/cgroup, so the probe reads its effective limits directly.
	hc.CgroupnsMode = container.CgroupnsModePrivate

	resp, err := p.client.ContainerCreate(ctx,
		&container.Config{
			Image:      p.cfg.RunnerImage,
			User:       runnerUser,
			Entrypoint: []string{"/bin/sh", "-c", strictProbeScript},
			Labels: map[string]string{
				// The probe is deliberately not a managed runner: it must
				// never be adopted or removed by the reconciliation logic.
				LabelManaged:  "false",
				LabelInstance: p.instance,
			},
		},
		hc, nil, nil, strictProbeName,
	)
	if err != nil {
		return fmt.Errorf("strict resource limit probe: cannot create probe container: %w", p.registry.RedactError(err))
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := p.client.ContainerRemove(cleanup, resp.ID, container.RemoveOptions{Force: true}); err != nil && !errdefs.IsNotFound(err) {
			p.logger.Warn("failed to remove strict limit probe container",
				slog.String("container", shortID(resp.ID)),
				slog.String("error", p.registry.RedactError(err).Error()))
		}
	}()

	if err := p.client.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		return fmt.Errorf("strict resource limit probe: cannot start probe container: %w", p.registry.RedactError(err))
	}

	waitCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	statusCh, errCh := p.client.ContainerWait(waitCtx, resp.ID, container.WaitConditionNotRunning)
	select {
	case err := <-errCh:
		return fmt.Errorf("strict resource limit probe: waiting for probe container: %w", p.registry.RedactError(err))
	case st := <-statusCh:
		if st.Error != nil {
			return fmt.Errorf("strict resource limit probe: probe container wait error: %s", st.Error.Message)
		}
		if st.StatusCode != 0 {
			return fmt.Errorf("strict resource limit probe: probe container exited with status %d", st.StatusCode)
		}
	}

	logs, err := p.client.ContainerLogs(ctx, resp.ID, container.LogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		return fmt.Errorf("strict resource limit probe: cannot read probe output: %w", p.registry.RedactError(err))
	}
	defer func() { _ = logs.Close() }()
	var stdout, stderr strings.Builder
	if _, err := stdcopy.StdCopy(&stdout, &stderr, io.LimitReader(logs, 64*1024)); err != nil {
		return fmt.Errorf("strict resource limit probe: cannot decode probe output: %w", err)
	}

	if err := checkEffectiveLimits(hc.Resources, stdout.String()); err != nil {
		return fmt.Errorf("strict resource limit probe failed: %w; the daemon cannot independently enforce the configured runner limits (see docs/configuration.md)", err)
	}

	p.logger.Info("strict resource limits verified inside a probe container",
		slog.Int64("memory_bytes", hc.Memory),
		slog.Int64("nano_cpus", hc.NanoCPUs),
		slog.Int64("pids_limit", derefInt64(hc.PidsLimit)),
	)
	return nil
}

// checkEffectiveLimits compares the requested resources with the cgroup
// values reported by the probe (see strictProbeScript). Every requested
// limit must be present and equal; "max" or a missing value means the limit
// is not enforced.
func checkEffectiveLimits(want container.Resources, probeOutput string) error {
	got := map[string]string{}
	for _, line := range strings.Split(probeOutput, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok {
			got[k] = strings.TrimSpace(v)
		}
	}
	if got["cgroup"] == "" {
		return fmt.Errorf("probe produced no cgroup information")
	}

	var problems []string
	if want.Memory > 0 {
		if v, ok := got["memory"]; !ok || v == "" || v == "max" {
			problems = append(problems, fmt.Sprintf("memory limit not enforced (requested %d bytes, effective %q)", want.Memory, v))
		} else if n, err := strconv.ParseInt(v, 10, 64); err != nil || n != want.Memory {
			problems = append(problems, fmt.Sprintf("memory limit mismatch (requested %d bytes, effective %q)", want.Memory, v))
		}
	}
	if want.Memory > 0 && want.MemorySwap == want.Memory {
		// No swap: cgroup v2 reports the swap allowance alone (must be 0),
		// v1 the memory+swap total (must equal the memory limit).
		key, expect := "swap", "0"
		if got["cgroup"] == "v1" {
			key, expect = "memsw", strconv.FormatInt(want.Memory, 10)
		}
		if v := got[key]; v != expect {
			problems = append(problems, fmt.Sprintf("swap limit not enforced (requested no swap, effective %s=%q)", key, v))
		}
	}
	if want.NanoCPUs > 0 {
		v, ok := got["cpu"]
		quota, period, perr := parseCPUMax(v)
		switch {
		case !ok || v == "" || perr != nil:
			problems = append(problems, fmt.Sprintf("CPU limit not enforced (requested %d nano-CPUs, effective %q)", want.NanoCPUs, v))
		case quota*1_000_000_000/period != want.NanoCPUs:
			problems = append(problems, fmt.Sprintf("CPU limit mismatch (requested %d nano-CPUs, effective quota %d per %dus period)", want.NanoCPUs, quota, period))
		}
	}
	if want.PidsLimit != nil && *want.PidsLimit > 0 {
		if v, ok := got["pids"]; !ok || v == "" || v == "max" {
			problems = append(problems, fmt.Sprintf("PIDs limit not enforced (requested %d, effective %q)", *want.PidsLimit, v))
		} else if n, err := strconv.ParseInt(v, 10, 64); err != nil || n != *want.PidsLimit {
			problems = append(problems, fmt.Sprintf("PIDs limit mismatch (requested %d, effective %q)", *want.PidsLimit, v))
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// parseCPUMax parses a "<quota> <period>" pair (cgroup v2 cpu.max, or the
// v1 cfs quota/period pair). An unlimited quota ("max" or -1) is an error.
func parseCPUMax(v string) (quota, period int64, err error) {
	fields := strings.Fields(v)
	if len(fields) != 2 {
		return 0, 0, fmt.Errorf("malformed cpu limit %q", v)
	}
	quota, err = strconv.ParseInt(fields[0], 10, 64)
	if err != nil || quota <= 0 {
		return 0, 0, fmt.Errorf("cpu quota unlimited or invalid: %q", fields[0])
	}
	period, err = strconv.ParseInt(fields[1], 10, 64)
	if err != nil || period <= 0 {
		return 0, 0, fmt.Errorf("invalid cpu period %q", fields[1])
	}
	return quota, period, nil
}

func derefInt64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// infoIsRootless reports whether the daemon identifies itself as rootless.
// A rootless daemon publishes "name=rootless" in its SecurityOptions (see
// moby daemon/info.go fillSecurityOptions), which is the authoritative
// signal exposed through the Docker API.
func infoIsRootless(info system.Info) bool {
	for _, opt := range info.SecurityOptions {
		if opt == "name=rootless" {
			return true
		}
	}
	return false
}

func versionSupported(v string) bool {
	return compareVersions(v, minAPIVersion) >= 0 && compareVersions(v, maxAPIVersion) <= 0
}

func compareVersions(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := range n {
		var ai, bi int
		if i < len(as) {
			_, _ = fmt.Sscanf(as[i], "%d", &ai)
		}
		if i < len(bs) {
			_, _ = fmt.Sscanf(bs[i], "%d", &bi)
		}
		if ai != bi {
			if ai < bi {
				return -1
			}
			return 1
		}
	}
	return 0
}

// EnsureImage pulls the runner image if it is not present locally. When
// digest enforcement is enabled the reference must be immutable and the
// pulled image must be present under the pinned digest.
func (p *Provisioner) EnsureImage(ctx context.Context) error {
	ref, err := reference.ParseNormalizedNamed(p.cfg.RunnerImage)
	if err != nil {
		return fmt.Errorf("invalid RUNNER_IMAGE %q: %w", p.cfg.RunnerImage, p.registry.RedactError(err))
	}
	digested, isDigested := ref.(reference.Digested)

	if p.cfg.RequireRunnerImageDigest && !isDigested {
		return fmt.Errorf("RUNNER_IMAGE must include an immutable @sha256 digest when REQUIRE_RUNNER_IMAGE_DIGEST=true (got %q)", p.cfg.RunnerImage)
	}

	_, err = p.client.ImageInspect(ctx, p.cfg.RunnerImage)
	if err == nil {
		p.logger.Info("runner image already present", slog.String("image", p.cfg.RunnerImage))
		return nil
	}
	if !errdefs.IsNotFound(err) {
		return fmt.Errorf("failed to inspect runner image: %w", p.registry.RedactError(err))
	}

	p.logger.Info("pulling runner image", slog.String("image", reference.FamiliarString(ref)))
	reader, err := p.client.ImagePull(ctx, p.cfg.RunnerImage, image.PullOptions{})
	if err != nil {
		return fmt.Errorf("failed to pull runner image: %w", p.registry.RedactError(err))
	}
	defer func() { _ = reader.Close() }()
	if err := decodePullResponse(reader); err != nil {
		return fmt.Errorf("runner image pull failed: %w", p.registry.RedactError(err))
	}

	if isDigested {
		// The registry manifest digest is not necessarily the local image
		// ID; inspecting the bare digest can fail even when the correct
		// image was pulled. Inspect the complete immutable reference
		// instead, which resolves against the local image store by
		// repository@digest.
		if _, err := p.client.ImageInspect(ctx, p.cfg.RunnerImage); err != nil {
			return fmt.Errorf("pulled image does not match pinned digest %s: %w", digested.Digest().String(), p.registry.RedactError(err))
		}
	}
	return nil
}

// pullStreamEvent is one JSON line of the Docker image pull response stream.
// The daemon reports pull failures inside the stream (status 500 with an
// "error" field) even though the HTTP response itself succeeded.
type pullStreamEvent struct {
	Error       string `json:"error"`
	ErrorDetail struct {
		Message string `json:"message"`
	} `json:"errorDetail"`
}

// decodePullResponse consumes the image pull JSON stream and fails on the
// first reported error. The stream is fully drained so the connection can be
// reused and deferred close is effective.
func decodePullResponse(reader io.Reader) error {
	dec := json.NewDecoder(reader)
	for {
		var ev pullStreamEvent
		if err := dec.Decode(&ev); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("malformed image pull response: %w", err)
		}
		if ev.Error != "" {
			return fmt.Errorf("daemon pull error: %s", ev.Error)
		}
		if ev.ErrorDetail.Message != "" {
			return fmt.Errorf("daemon pull error: %s", ev.ErrorDetail.Message)
		}
	}
}

// runnerUser is runner:docker in the official actions-runner image.
const runnerUser = "1001:123"

// CreateRunner provisions a new hardened runner container for one job and
// starts it. The JIT config is sensitive: it is passed only as the runner's
// JITCONFIG environment variable, is registered for transient redaction, is
// never logged and is never mounted as a file.
//
// When the container was created but could not be started, the container ID
// is returned together with the error: the container exists and the caller
// owns its cleanup (removal is retried until confirmed). An empty ID with an
// error means the daemon reported no container; if the create response was
// lost the container is found later through its ownership labels.
func (p *Provisioner) CreateRunner(ctx context.Context, runnerName, jitConfig, jobID string) (string, error) {
	// Transient: the JIT config is single-use and expires with the runner,
	// so it is not retained for the whole process lifetime.
	p.registry.AddTransient(jitConfig)

	env := []string{
		"RUNNER_MANUALLY_TRAP_SIG=1",
		"ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT=1",
		"ACTIONS_RUNNER_INPUT_JITCONFIG=" + jitConfig,
	}

	// Full ownership identity: managed + instance + scale set + runner name.
	// Deletion validates the complete identity, so containers created by a
	// different deployment (even with the same instance ID) are never
	// removed by this controller.
	labels := map[string]string{
		LabelManaged:  "true",
		LabelInstance: p.instance,
		LabelRunner:   runnerName,
	}
	if p.scaleSetID != 0 {
		labels[LabelScaleSet] = strconv.Itoa(p.scaleSetID)
	}
	if p.scaleSetName != "" {
		labels[LabelScaleSetName] = p.scaleSetName
	}
	if jobID != "" {
		labels[LabelJobID] = jobID
	}

	resp, err := p.client.ContainerCreate(ctx,
		&container.Config{
			Image:      p.cfg.RunnerImage,
			User:       runnerUser,
			Entrypoint: []string{"/home/runner/run.sh"},
			Env:        env,
			Labels:     labels,
		},
		p.runnerHostConfig(), nil, nil, runnerName,
	)
	if err != nil {
		return "", fmt.Errorf("failed to create runner container %q: %w", runnerName, p.registry.RedactError(err))
	}

	if err := p.client.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		// The container exists: return its ID so the controller tracks it
		// and removes it with confirmation instead of losing it.
		return resp.ID, fmt.Errorf("failed to start runner container %q: %w", runnerName, p.registry.RedactError(err))
	}

	p.logger.Info("runner container started",
		slog.String("runner", runnerName),
		slog.String("container", shortID(resp.ID)),
	)
	return resp.ID, nil
}

// runnerHostConfig builds the hardened HostConfig for runner containers,
// including bounded log rotation.
func (p *Provisioner) runnerHostConfig() *container.HostConfig {
	hc := p.RunnerHostConfig()
	// Bounded container logging: unbounded json-file logs can fill the
	// daemon's storage with verbose job output.
	hc.LogConfig = container.LogConfig{
		Type: "json-file",
		Config: map[string]string{
			"max-size": "10m",
			"max-file": "3",
		},
	}
	return hc
}

// RunnerHostConfig builds the hardened HostConfig for runner containers.
// It is exported for testing the exact Docker API payload.
func (p *Provisioner) RunnerHostConfig() *container.HostConfig {
	hc := &container.HostConfig{
		CapAdd:         []string{},
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges:true"},
		NetworkMode:    container.NetworkMode("bridge"),
		IpcMode:        container.IpcMode("private"),
		PidMode:        container.PidMode(""), // new private PID namespace; the daemon rejects "private"
		ReadonlyRootfs: false,                 // the official runner requires writable registration and execution paths
		RestartPolicy:  container.RestartPolicy{Name: "no"},
		PortBindings:   nat.PortMap{},
		Binds:          []string{},
		Mounts:         nil,
		Devices:        nil,
		ExtraHosts:     nil,
		Links:          nil,
		VolumesFrom:    nil,
		GroupAdd:       nil,
		Sysctls:        nil,
		Privileged:     false,
	}

	if p.cfg.RunnerResourceLimitMode == config.LimitModeAggregate {
		// Aggregate mode: no per-runner cgroup limits; the outer daemon
		// budget is the enforcement boundary.
		hc.Resources = container.Resources{}
	} else {
		pids := p.cfg.RunnerPIDsLimit
		memory := p.cfg.RunnerMemoryMiB * 1024 * 1024
		hc.Resources = container.Resources{
			Memory: memory,
			// MemorySwap is the memory+swap total. Left unset, Docker
			// allows swap equal to the memory limit, doubling the
			// effective budget; equal to Memory, the runner gets no swap.
			MemorySwap: memory,
			NanoCPUs:   p.cfg.RunnerNanoCPUs,
			PidsLimit:  &pids,
		}
	}
	return hc
}

// Inspect returns safe-to-log container state for reconciliation. The full
// inspect response is never logged or returned because it contains the JIT
// configuration in the container environment.
func (p *Provisioner) Inspect(ctx context.Context, containerID string) (container.Summary, error) {
	insp, err := p.client.ContainerInspect(ctx, containerID)
	if err != nil {
		return container.Summary{}, p.registry.RedactError(err)
	}
	state := ""
	if insp.State != nil {
		state = insp.State.Status
	}
	return container.Summary{
		ID:     insp.ID,
		Names:  []string{insp.Name},
		State:  container.ContainerState(state), //nolint:unconvert // SDK type requires conversion
		Status: state,
		Labels: insp.Config.Labels,
		Image:  insp.Config.Image,
	}, nil
}

// removeContainer stops and removes a container after verifying ownership
// labels. Unmanaged containers are never touched. When the provisioner knows
// the active scale set identity, the container's scale set labels must match
// it: this prevents removal of containers belonging to a different scale set
// even when the instance identifier is shared.
func (p *Provisioner) removeContainer(ctx context.Context, containerID string) error {
	insp, err := p.client.ContainerInspect(ctx, containerID)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return nil // already gone
		}
		return p.registry.RedactError(err)
	}
	if !p.ownsContainer(insp) {
		return fmt.Errorf("refusing to remove container %s: missing %s=true ownership label for instance %q",
			shortID(containerID), LabelManaged, p.instance)
	}

	timeout := 10
	if err := p.client.ContainerStop(ctx, containerID, container.StopOptions{Timeout: &timeout}); err != nil && !errdefs.IsNotFound(err) {
		p.logger.Warn("failed to stop runner container",
			slog.String("container", shortID(containerID)),
			slog.String("error", p.registry.RedactError(err).Error()))
	}
	if err := p.client.ContainerRemove(ctx, containerID, container.RemoveOptions{Force: false}); err != nil && !errdefs.IsNotFound(err) {
		return p.registry.RedactError(err)
	}
	p.logger.Info("runner container removed", slog.String("container", shortID(containerID)))
	return nil
}

// Remove stops (if running) and removes a managed runner container.
func (p *Provisioner) Remove(ctx context.Context, containerID string) error {
	return p.removeContainer(ctx, containerID)
}

// ownsContainer reports whether the container belongs to this controller
// instance and (once known) the active scale set. Containers created before
// the scale set identity was recorded (no scale set labels) are accepted by
// instance match alone; containers carrying scale set labels must match the
// active scale set exactly.
func (p *Provisioner) ownsContainer(insp container.InspectResponse) bool {
	if insp.Config == nil {
		return false
	}
	labels := insp.Config.Labels
	if labels[LabelManaged] != "true" || labels[LabelInstance] != p.instance {
		return false
	}
	if p.scaleSetID != 0 {
		if id := labels[LabelScaleSet]; id != "" && id != strconv.Itoa(p.scaleSetID) {
			return false
		}
	}
	return true
}

// ListManaged returns all runner containers owned by this controller
// instance and (once known) the active scale set, in any state. Containers
// without ownership labels are never returned and are never deleted.
func (p *Provisioner) ListManaged(ctx context.Context) ([]container.Summary, error) {
	filters := filters.NewArgs()
	filters.Add("label", LabelManaged+"=true")
	filters.Add("label", LabelInstance+"="+p.instance)

	list, err := p.client.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters,
	})
	if err != nil {
		return nil, p.registry.RedactError(err)
	}

	// Enforce the full ownership identity: containers belonging to a
	// different scale set are excluded even when the instance label matches.
	if p.scaleSetID != 0 {
		want := strconv.Itoa(p.scaleSetID)
		kept := list[:0]
		for _, s := range list {
			if id, ok := s.Labels[LabelScaleSet]; ok && id != want {
				continue
			}
			kept = append(kept, s)
		}
		list = kept
	}
	return list, nil
}

// IsRunning reports whether the container is currently running.
func (p *Provisioner) IsRunning(ctx context.Context, containerID string) (bool, error) {
	insp, err := p.client.ContainerInspect(ctx, containerID)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return false, nil
		}
		return false, p.registry.RedactError(err)
	}
	return insp.State != nil && insp.State.Running, nil
}

// StartedAt returns the container's start time, used for idle and lifetime
// timeouts.
func (p *Provisioner) StartedAt(ctx context.Context, containerID string) (time.Time, error) {
	insp, err := p.client.ContainerInspect(ctx, containerID)
	if err != nil {
		return time.Time{}, p.registry.RedactError(err)
	}
	if insp.State == nil {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, insp.State.StartedAt)
	if err != nil {
		// An unparseable start time is not fatal: callers treat a zero time
		// as "unknown" and skip timeout-based decisions for this runner.
		return time.Time{}, nil //nolint:nilerr // intentional: unknown start time degrades gracefully
	}
	return t, nil
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// Close releases the Docker client connection.
func (p *Provisioner) Close() { _ = p.client.Close() }
