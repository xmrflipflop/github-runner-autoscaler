package docker

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
)

// Owner is the local ownership identity of one scale set.
type Owner struct {
	// LocalID is the stable local scale set ID (scale_sets[].id).
	LocalID string
	// GitHubURL is the normalised registration scope (config.Scope.Key).
	GitHubURL string
	// AdoptLegacy lets this scale set own legacy containers created by a
	// 1.x controller, which carry no local ID or scope label.
	AdoptLegacy bool
}

// IsLegacy reports whether a container carries no local scale set ID, i.e.
// was created by a single-scale-set 1.x controller.
func IsLegacy(labels map[string]string) bool { return labels[LabelLocalID] == "" }

// ScaleSetProvisioner is the view of the shared Docker daemon for one scale
// set. Every container it creates carries the scale set's full ownership
// identity, and it lists and removes only containers whose labels prove they
// belong to this scale set; containers of other scale sets, other instances
// or unmanaged containers are never returned or touched.
type ScaleSetProvisioner struct {
	p      *Provisioner
	owner  Owner
	logger *slog.Logger

	mu           sync.Mutex
	scaleSetID   int
	scaleSetName string
}

// ForScaleSet returns the provisioner view of one scale set.
func (p *Provisioner) ForScaleSet(owner Owner) *ScaleSetProvisioner {
	return &ScaleSetProvisioner{p: p, owner: owner, logger: p.logger.With("scale_set", owner.LocalID)}
}

// Owner returns the ownership identity of the view.
func (s *ScaleSetProvisioner) Owner() Owner { return s.owner }

// SetScaleSetIdentity records the resolved remote scale set so new
// containers carry it and ownership checks compare it.
func (s *ScaleSetProvisioner) SetScaleSetIdentity(id int, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scaleSetID = id
	s.scaleSetName = name
}

func (s *ScaleSetProvisioner) remote() (int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scaleSetID, s.scaleSetName
}

// Owns reports whether a container with these labels belongs to this scale
// set: managed by this instance, carrying this scale set's local ID (or, for
// the legacy adopter only, no local ID), no conflicting scope, and no
// conflicting remote scale set ID once that is known.
func (s *ScaleSetProvisioner) Owns(labels map[string]string) bool {
	if labels[LabelManaged] != "true" || labels[LabelInstance] != s.p.instance {
		return false
	}
	if local := labels[LabelLocalID]; local != "" {
		if local != s.owner.LocalID {
			return false
		}
	} else if !s.owner.AdoptLegacy {
		return false
	}
	if u := labels[LabelGitHubURL]; u != "" && u != s.owner.GitHubURL {
		return false
	}
	if id, _ := s.remote(); id != 0 {
		if l := labels[LabelScaleSet]; l != "" && l != strconv.Itoa(id) {
			return false
		}
	}
	return true
}

// EnsureImage delegates to the shared provisioner.
func (s *ScaleSetProvisioner) EnsureImage(ctx context.Context) error { return s.p.EnsureImage(ctx) }

// Close is a no-op: the Docker connection is shared and closed by the
// Provisioner.
func (s *ScaleSetProvisioner) Close() {}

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
func (s *ScaleSetProvisioner) CreateRunner(ctx context.Context, runnerName, jitConfig, jobID string) (string, error) {
	p := s.p
	// Transient: the JIT config is single-use and expires with the runner,
	// so it is not retained for the whole process lifetime.
	p.registry.AddTransient(jitConfig)

	env := []string{
		"RUNNER_MANUALLY_TRAP_SIG=1",
		"ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT=1",
		"ACTIONS_RUNNER_INPUT_JITCONFIG=" + jitConfig,
	}

	// Full ownership identity. Deletion validates it, so containers of a
	// different scale set or deployment are never removed by this view.
	labels := map[string]string{
		LabelManaged:   "true",
		LabelInstance:  p.instance,
		LabelLocalID:   s.owner.LocalID,
		LabelGitHubURL: s.owner.GitHubURL,
		LabelRunner:    runnerName,
	}
	id, name := s.remote()
	if id != 0 {
		labels[LabelScaleSet] = strconv.Itoa(id)
	}
	if name != "" {
		labels[LabelScaleSetName] = name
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

	s.logger.Info("runner container started",
		slog.String("runner", runnerName),
		slog.String("container", shortID(resp.ID)),
	)
	return resp.ID, nil
}

// Remove stops (if running) and removes a runner container of this scale
// set after verifying its ownership labels. A container that is already gone
// counts as removed. A container of another scale set, another instance or
// without ownership labels is never touched.
func (s *ScaleSetProvisioner) Remove(ctx context.Context, containerID string) error {
	p := s.p
	insp, err := p.client.ContainerInspect(ctx, containerID)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return nil // already gone
		}
		return p.registry.RedactError(err)
	}
	if insp.Config == nil || !s.Owns(insp.Config.Labels) {
		return fmt.Errorf("refusing to remove container %s: it is not owned by scale set %q of instance %q",
			shortID(containerID), s.owner.LocalID, p.instance)
	}

	timeout := 10
	if err := p.client.ContainerStop(ctx, containerID, container.StopOptions{Timeout: &timeout}); err != nil && !errdefs.IsNotFound(err) {
		s.logger.Warn("failed to stop runner container",
			slog.String("container", shortID(containerID)),
			slog.String("error", p.registry.RedactError(err).Error()))
	}
	if err := p.client.ContainerRemove(ctx, containerID, container.RemoveOptions{Force: false}); err != nil && !errdefs.IsNotFound(err) {
		return p.registry.RedactError(err)
	}
	s.logger.Info("runner container removed", slog.String("container", shortID(containerID)))
	return nil
}

// ListManaged returns the runner containers owned by this scale set, in any
// state.
func (s *ScaleSetProvisioner) ListManaged(ctx context.Context) ([]container.Summary, error) {
	all, err := s.p.ListAll(ctx)
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, c := range all {
		if s.Owns(c.Labels) {
			out = append(out, c)
		}
	}
	return out, nil
}

// IsRunning reports whether the container is currently running.
func (s *ScaleSetProvisioner) IsRunning(ctx context.Context, containerID string) (bool, error) {
	insp, err := s.p.client.ContainerInspect(ctx, containerID)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return false, nil
		}
		return false, s.p.registry.RedactError(err)
	}
	return insp.State != nil && insp.State.Running, nil
}

// StartedAt returns the container's start time, used for idle and lifetime
// timeouts.
func (s *ScaleSetProvisioner) StartedAt(ctx context.Context, containerID string) (time.Time, error) {
	insp, err := s.p.client.ContainerInspect(ctx, containerID)
	if err != nil {
		return time.Time{}, s.p.registry.RedactError(err)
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
