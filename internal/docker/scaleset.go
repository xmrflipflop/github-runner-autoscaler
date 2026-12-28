package docker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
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
	// Name is the configured remote scale set name. Containers must carry
	// it (compared case-insensitively, like GitHub does).
	Name string
	// AdoptLegacy lets this scale set own legacy containers created by a
	// 1.x controller, which carry no local ID or scope label.
	AdoptLegacy bool
}

// Ownership classifies a container against one scale set's identity.
type Ownership int

const (
	// NotOwned: the container does not claim this scale set (another
	// instance, another local ID, unmanaged, or a legacy container while
	// this scale set does not adopt legacy runners).
	NotOwned Ownership = iota
	// Owned: the complete ownership identity is present and verified:
	// managed, instance, local ID, normalised scope, remote scale set ID
	// and name, runner name (legacy containers: everything but local ID and
	// scope, for the adopter only).
	Owned
	// Unverified: every label matches the local identity, but the remote
	// scale set identity is not known yet (neither resolved from GitHub nor
	// recorded in persistent state). The container is tracked and counted,
	// but never removed until the remote identity is established.
	Unverified
	// Conflict: the container claims this scale set but a required label
	// is missing or contradicts the identity (another scope, another remote
	// scale set, another name, or a current-format container without a
	// local ID). It is quarantined: counted, never adopted, never removed.
	Conflict
)

func (o Ownership) String() string {
	switch o {
	case Owned:
		return "owned"
	case Unverified:
		return "unverified"
	case Conflict:
		return "conflict"
	default:
		return "not-owned"
	}
}

// ErrOwnershipUnverified is returned by Remove for a container whose remote
// scale set identity is not established yet; the caller retries later.
var ErrOwnershipUnverified = errors.New("container ownership is not verified yet (remote scale set identity unknown)")

// ErrCreateRejected marks a container creation the daemon definitively
// rejected (invalid request, missing image): no container was created. Any
// other failure (timeout, cancellation, connection loss, server error) is
// ambiguous: the daemon may still create the container after the client
// gave up, so the caller must find it through its labels or hold capacity.
var ErrCreateRejected = errors.New("container creation rejected by the daemon")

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
	// expectedID is the remote scale set ID recorded in persistent state,
	// used to verify ownership before the remote scale set is resolved.
	expectedID int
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

// SetExpectedScaleSetID records the remote scale set ID persisted by an
// earlier run, so ownership can be verified at startup before the remote
// scale set is resolved again.
func (s *ScaleSetProvisioner) SetExpectedScaleSetID(id int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expectedID = id
}

func (s *ScaleSetProvisioner) remote() (int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.scaleSetID, s.scaleSetName
}

// knownID is the remote scale set ID ownership is verified against: the
// resolved one, else the persisted one (0 = unknown).
func (s *ScaleSetProvisioner) knownID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.scaleSetID != 0 {
		return s.scaleSetID
	}
	return s.expectedID
}

// Classify classifies a container with these labels against this scale
// set's ownership identity (see Ownership). Missing labels are never
// accepted because other labels match: a current-format container must
// carry the complete identity, and a container without a local ID is only
// a legacy (1.x) container if it also carries no scope label.
func (s *ScaleSetProvisioner) Classify(labels map[string]string) Ownership {
	return ClassifyLabels(labels, s.p.instance, s.owner, s.knownID())
}

// ClassifyLabels is Classify for an explicit instance, identity and known
// remote scale set ID (0 = unknown).
func ClassifyLabels(labels map[string]string, instance string, owner Owner, knownID int) Ownership {
	if labels[LabelManaged] != "true" || labels[LabelInstance] != instance {
		return NotOwned
	}
	local := labels[LabelLocalID]
	switch {
	case local != "" && local != owner.LocalID:
		return NotOwned
	case local == "" && !owner.AdoptLegacy:
		return NotOwned
	case local != "" && labels[LabelGitHubURL] != owner.GitHubURL:
		// Missing scope, or a local ID re-bound to another scope: an
		// identity change never transfers ownership.
		return Conflict
	case local == "" && labels[LabelGitHubURL] != "":
		// A current-format container that lost its local ID is malformed,
		// never a legacy container.
		return Conflict
	}
	if labels[LabelRunner] == "" {
		return Conflict
	}
	if name := labels[LabelScaleSetName]; name == "" || (owner.Name != "" && !strings.EqualFold(name, owner.Name)) {
		return Conflict
	}
	id, err := strconv.Atoi(labels[LabelScaleSet])
	if err != nil || id <= 0 {
		return Conflict
	}
	if knownID == 0 {
		return Unverified
	}
	if id != knownID {
		return Conflict
	}
	return Owned
}

// Owns reports whether a container with these labels is attributed to this
// scale set for tracking and capacity accounting: Owned or Unverified.
// Destructive operations additionally require Owned (see Remove).
func (s *ScaleSetProvisioner) Owns(labels map[string]string) bool {
	o := s.Classify(labels)
	return o == Owned || o == Unverified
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

	id, name := s.remote()
	if id == 0 {
		// A container without the remote identity could never be verified
		// (Classify would quarantine it): refuse before creating anything.
		return "", fmt.Errorf("refusing to create runner container %q: %w: the remote scale set is not resolved", runnerName, ErrCreateRejected)
	}
	if name == "" {
		name = s.owner.Name
	}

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
		LabelScaleSet:  strconv.Itoa(id),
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
		if errdefs.IsInvalidArgument(err) || errdefs.IsNotFound(err) {
			// The daemon answered with a definitive rejection; container
			// creation rolls back on such errors, so nothing exists.
			return "", fmt.Errorf("failed to create runner container %q: %w: %w", runnerName, ErrCreateRejected, p.registry.RedactError(err))
		}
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
	if insp.Config == nil {
		return fmt.Errorf("refusing to remove container %s: it carries no ownership labels", shortID(containerID))
	}
	switch o := s.Classify(insp.Config.Labels); o {
	case Owned:
	case Unverified:
		return fmt.Errorf("refusing to remove container %s: %w", shortID(containerID), ErrOwnershipUnverified)
	default:
		return fmt.Errorf("refusing to remove container %s: it is not owned by scale set %q of instance %q (%s)",
			shortID(containerID), s.owner.LocalID, p.instance, o)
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
