// Package docker implements the hardened Docker runner provisioner. It
// communicates with a dedicated (rootless) Docker daemon over a private Unix
// socket or mTLS endpoint and applies a strict security profile to every
// provisioned runner through the Docker API.
package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/system"
	"github.com/docker/docker/client"
	"github.com/docker/go-connections/nat"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
)

// Ownership label keys applied to every managed runner container.
const (
	LabelManaged  = "io.github-runner-autoscaler.managed"
	LabelInstance = "io.github-runner-autoscaler.instance"
	LabelScaleSet = "io.github-runner-autoscaler.scale-set-id"
	LabelRunner   = "io.github-runner-autoscaler.runner-name"
	LabelJobID    = "io.github-runner-autoscaler.job-id"
)

// Supported daemon API version range. Docker 28.x negotiates 1.24–1.51+.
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

// Provisioner creates, starts, inspects and removes hardened runner
// containers against a dedicated Docker daemon.
type Provisioner struct {
	client   *client.Client
	cfg      *config.Config
	registry *security.SecretRegistry
	logger   *slog.Logger
	instance string
}

// NewProvisioner connects to the configured Docker daemon, verifies it is
// usable and (by default) rootless, and returns a provisioner. It fails
// closed: an unavailable or incompatible daemon produces a clear error and
// never silently falls back to another endpoint.
func NewProvisioner(ctx context.Context, cfg *config.Config, registry *security.SecretRegistry, logger *slog.Logger) (*Provisioner, error) {
	host := cfg.DockerHost
	cl, err := client.NewClientWithOpts(
		client.WithHost(host),
		client.WithAPIVersionNegotiation(),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create Docker client for %s: %w", host, registry.RedactError(err))
	}

	p := &Provisioner{client: cl, cfg: cfg, registry: registry, logger: logger, instance: cfg.ControllerInst}

	if err := p.verifyDaemon(ctx); err != nil {
		_ = cl.Close()
		return nil, err
	}
	return p, nil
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
	if !versionSupported(version.APIVersion) {
		return fmt.Errorf("negotiated Docker API version %q is outside the supported range [%s, %s]", version.APIVersion, minAPIVersion, maxAPIVersion)
	}

	if p.cfg.RunnerResourceLimitMode == config.LimitModeStrict && !info.PidsLimit {
		return errors.New("RUNNER_RESOURCE_LIMIT_MODE=strict requires daemon PidsLimit support, but the daemon reports none")
	}

	p.logger.Info("connected to Docker daemon",
		slog.String("host", p.cfg.DockerHost),
		slog.Bool("rootless", infoIsRootless(info)),
		slog.String("api_version", version.APIVersion),
		slog.String("operating_system", info.OperatingSystem),
		slog.String("architecture", info.Architecture),
	)
	return nil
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
	if _, err := io.Copy(io.Discard, reader); err != nil {
		return fmt.Errorf("failed to read image pull response: %w", p.registry.RedactError(err))
	}

	if isDigested {
		if _, err := p.client.ImageInspect(ctx, digested.Digest().String()); err != nil {
			return fmt.Errorf("pulled image does not match pinned digest: %w", p.registry.RedactError(err))
		}
	}
	return nil
}

// CreateRunner provisions a new hardened runner container for one job and
// starts it. The JIT config is sensitive: it is passed only as the runner's
// JITCONFIG environment variable, is registered for redaction, is never
// logged and is never mounted as a file.
func (p *Provisioner) CreateRunner(ctx context.Context, runnerName, jitConfig, jobID string) (string, error) {
	p.registry.Add(jitConfig)

	env := []string{
		"RUNNER_MANUALLY_TRAP_SIG=1",
		"ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT=1",
		"ACTIONS_RUNNER_INPUT_JITCONFIG=" + jitConfig,
	}

	labels := map[string]string{
		LabelManaged:  "true",
		LabelInstance: p.instance,
		LabelRunner:   runnerName,
	}
	if jobID != "" {
		labels[LabelJobID] = jobID
	}

	resp, err := p.client.ContainerCreate(ctx,
		&container.Config{
			Image:      p.cfg.RunnerImage,
			User:       "1001:123", // runner:docker in the official actions-runner image
			Entrypoint: []string{"/home/runner/run.sh"},
			Env:        env,
			Labels:     labels,
		},
		p.RunnerHostConfig(), nil, nil, runnerName,
	)
	if err != nil {
		return "", fmt.Errorf("failed to create runner container %q: %w", runnerName, p.registry.RedactError(err))
	}

	if err := p.client.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		// Clean up the created-but-unstarted container so failed startups do
		// not leak containers.
		_ = p.removeContainer(context.WithoutCancel(ctx), resp.ID)
		return "", fmt.Errorf("failed to start runner container %q: %w", runnerName, p.registry.RedactError(err))
	}

	p.logger.Info("runner container started",
		slog.String("runner", runnerName),
		slog.String("container", shortID(resp.ID)),
	)
	return resp.ID, nil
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
		PidMode:        container.PidMode("private"),
		ReadonlyRootfs: false, // the official runner requires writable registration and execution paths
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
		hc.Resources = container.Resources{
			Memory:    p.cfg.RunnerMemoryMiB * 1024 * 1024,
			NanoCPUs:  p.cfg.RunnerNanoCPUs,
			PidsLimit: &pids,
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
// labels. Unmanaged containers are never touched.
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

func (p *Provisioner) ownsContainer(insp container.InspectResponse) bool {
	if insp.Config == nil {
		return false
	}
	return insp.Config.Labels[LabelManaged] == "true" && insp.Config.Labels[LabelInstance] == p.instance
}

// ListManaged returns all runner containers owned by this controller
// instance, in any state. Containers without ownership labels are never
// returned and are never deleted.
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
