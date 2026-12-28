// Package controller orchestrates autoscaling for one or more runner scale
// sets sharing one Docker daemon and one global runner budget.
//
// A Manager (manager.go) owns the single event loop that makes every
// lifecycle decision, the global scheduler, recovery and readiness. Each
// configured scale set is driven by a Controller (this file): its own GitHub
// client, remote scale set, message session (session.go), lifecycle tracker,
// retry state and persisted state section. Listener messages of all scale
// sets and reconciliation ticks are processed strictly one at a time by the
// Manager's event loop.
package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"slices"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
	"github.com/docker/docker/api/types/container"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/docker"
	gh "github.com/xmrflipflop/github-runner-autoscaler/internal/github"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/reconcile"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/state"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/telemetry"
)

// RunnerProvisioner is the Docker-facing surface the controller needs. The
// interface keeps the controller unit-testable with fakes while the real
// implementation enforces the hardened container profile.
type RunnerProvisioner interface {
	// Owns reports whether a container with these labels is attributed to
	// the scale set (see docker.ScaleSetProvisioner.Owns).
	Owns(labels map[string]string) bool
	// Classify classifies a container against the scale set's ownership
	// identity (see docker.ScaleSetProvisioner.Classify).
	Classify(labels map[string]string) docker.Ownership
	EnsureImage(ctx context.Context) error
	CreateRunner(ctx context.Context, runnerName, jitConfig, jobID string) (string, error)
	Remove(ctx context.Context, containerID string) error
	ListManaged(ctx context.Context) ([]container.Summary, error)
	IsRunning(ctx context.Context, containerID string) (bool, error)
	StartedAt(ctx context.Context, containerID string) (time.Time, error)
	Close()
}

// JITConfigProvider generates just-in-time runner configurations through the
// GitHub Scale Set API. Abstracted so controller logic is testable without
// GitHub credentials.
type JITConfigProvider interface {
	GenerateJITConfig(ctx context.Context, scaleSetID int, runnerName string) (string, error)
}

// RunnerRegistry is the authoritative GitHub-side view of runners.
//
// Neither a Docker container start nor the existence of a runner identity
// proves readiness: GenerateJitRunnerConfig creates the identity (offline)
// before the runner process connects. Readiness is therefore taken from
// RunnerStatus (online/busy). A runner becomes idle only when GitHub reports
// it online and not busy; runners GitHub reports not connected beyond
// RUNNER_REGISTRATION_TIMEOUT are removed and their identity deregistered.
// The nil value (unset provider) disables these lookups: no readiness is
// then inferred and only the registration-timeout fallback applies.
type RunnerRegistry interface {
	// RunnerStatus reports whether the identity exists and whether the
	// runner is online and busy. Exists=false with a nil error is
	// authoritative.
	RunnerStatus(ctx context.Context, runnerName string) (gh.RunnerStatus, error)
	// DeregisterRunner removes the runner identity if it belongs to
	// scaleSetID, reporting whether one was removed (absent is not an
	// error). Identities of other scale sets are never removed
	// (gh.ErrRunnerNotOwned). It also withdraws a runner from scheduling:
	// GitHub refuses the removal with gh.ErrRunnerBusy while a job is
	// assigned to or running on the runner.
	DeregisterRunner(ctx context.Context, runnerName string, scaleSetID int) (bool, error)
}

// stateRunning is the Docker container state reported for running runners.
const stateRunning = "running"

// scaleSetResolver discovers or creates the remote scale set
// (*gh.Client.EnsureScaleSet).
type scaleSetResolver interface {
	EnsureScaleSet(ctx context.Context) (*scaleset.RunnerScaleSet, error)
}

// sessionOpener opens a message session for the remote scale set
// (*gh.Client.OpenSession).
type sessionOpener interface {
	OpenSession(ctx context.Context, scaleSetID int, owner string) (gh.MessageSession, error)
}

// GitHubScaleSet is the complete GitHub surface of one scale set, bound to
// its registration scope and credentials. *gh.Client implements it; tests
// substitute simulated GitHub sides.
type GitHubScaleSet interface {
	JITConfigProvider
	RunnerRegistry
	scaleSetResolver
	sessionOpener
	// SetScaleSetID records the resolved remote scale set ID in the
	// client's system info.
	SetScaleSetID(id int)
}

// Controller drives the lifecycle of ONE scale set. Its methods that make
// lifecycle decisions run inside the Manager's event loop; fields guarded by
// mu are also read by the session supervisor and health reporting.
type Controller struct {
	cfg *config.Config
	ss  config.ScaleSet
	mgr *Manager

	jit JITConfigProvider
	// registryLookup confirms runner registration with GitHub. It is set in
	// newController when the concrete client supports it (see
	// RunnerRegistry); tests may override it. Nil disables registration
	// confirmation.
	registryLookup RunnerRegistry
	resolver       scaleSetResolver
	sessions       sessionOpener
	verifier       scaleSetVerifier
	setSystemID    func(int)
	provision      RunnerProvisioner
	tracker        *reconcile.Tracker
	store          *state.ScaleSetStore
	registry       *security.SecretRegistry
	logger         *slog.Logger
	metrics        *telemetry.ScaleSetMetrics

	// scaleSetID is the resolved remote scale set ID (0 until resolved). It
	// is written under mu inside the event loop, which also reads it
	// directly; other goroutines use ScaleSetID().
	scaleSetID   int
	scaleSetName string

	mu sync.Mutex
	// lastStats are the statistics of the CURRENT session generation (nil
	// while demand is unknown: before a session's initial statistics were
	// processed, and after it ended). sessionGen counts sessions.
	lastStats    *scaleset.RunnerScaleSetStatistic
	sessionGen   uint64
	lastReconcil time.Time
	session      listener.Client
	// Outstanding long poll (see beginPoll): whether one is in flight, the
	// capacity it was issued with, the capacity of the last completed poll,
	// and the number of completed polls.
	polling    bool
	polled     int
	lastPolled int
	polls      uint64
	// delivering: the poll returned a message not yet processed by the
	// event loop; its capacity stays committed (polling stays true).
	delivering bool
	// invalidatedID is the remote scale set ID GitHub definitively reported
	// deleted or replaced while this scale set still referenced it (0 =
	// none). Identities of runners registered to it are still deregistered
	// against it (GitHub verifies the runner belongs to it).
	invalidatedID int
	// quarantined counts containers claiming this scale set whose ownership
	// conflicts with its identity; provisioning of this scale set is blocked
	// while any exists (its per-scale-set accounting is uncertain).
	quarantined int
	// advertiser is the running listener whose advertised capacity the
	// scheduler adjusts; advertised is the latest value.
	advertiser interface{ SetMaxRunners(int) }
	advertised int

	// cleanupRetry holds the per-runner bounded retry schedule for pending
	// removals. Owned by the event loop.
	cleanupRetry map[string]retryState

	// statusChecks throttles authoritative GitHub status lookups per
	// runner. Owned by the event loop.
	statusChecks map[string]time.Time

	// retireChecks throttles retirement attempts per runner (each attempt
	// performs a fresh GitHub status lookup and a withdrawal). Owned by the
	// event loop.
	retireChecks map[string]time.Time

	// pendingDeregister holds runner identities to deregister after their
	// container was confirmed gone without a job completion (failed
	// registration, unexpected termination, external deletion, stale
	// containers found at startup). Retried on a bounded schedule and
	// mirrored in the state store so a restart resumes them. Owned by the
	// event loop.
	pendingDeregister map[string]retryState

	// githubDegradedUntil suspends this scale set's GitHub calls after one
	// timed out, so one slow GitHub scope cannot stall the shared event loop
	// for every scale set. Owned by the event loop.
	githubDegradedUntil time.Time

	// passSpent is the time this scale set's maintenance GitHub calls
	// (status lookups, deregistrations) took in the current event-loop
	// operation; once it reaches the manager's githubPassBudget the
	// remaining calls are deferred to a later pass. Owned by the event loop.
	passSpent time.Duration

	// Session health (guarded by mu): the latest message-session poll, and
	// whether the session supervisor currently has no usable session.
	sessionOK     bool
	sessionLastOK time.Time
	sessionDown   bool
	sessionError  string
	resolveError  string

	// provisionFailures and lastProvisionFailure track consecutive
	// provisioning failures of this scale set for bounded
	// exponential-backoff retries (guarded by mu). UUID runner names make
	// per-runner attempt counting impossible, so the budget is per scale
	// set. The counter resets on the first success. A scale set in backoff
	// never blocks provisioning for other scale sets.
	provisionFailures    int
	lastProvisionFailure time.Time
}

// newController builds the controller of one scale set. client may be nil
// (tests wire the GitHub side through the setters).
func newController(m *Manager, ss config.ScaleSet, client GitHubScaleSet, provisioner RunnerProvisioner) *Controller {
	policy := reconcile.CapacityPolicy{
		MaxRunners:     ss.MaxRunners,
		MinIdleRunners: ss.MinIdleRunners,
	}
	c := &Controller{
		cfg:       m.cfg,
		ss:        ss,
		mgr:       m,
		provision: provisioner,
		tracker:   reconcile.NewTracker(policy, m.cfg.RunnerResourceLimitMode),
		store:     m.store.ScaleSet(ss.ID),
		registry:  m.registry,
		logger:    m.logger.With("component", "controller", "scale_set", ss.ID),
		metrics:   m.metrics.ScaleSet(ss.ID),

		cleanupRetry:      map[string]retryState{},
		statusChecks:      map[string]time.Time{},
		retireChecks:      map[string]time.Time{},
		pendingDeregister: map[string]retryState{},
	}
	if client != nil {
		c.jit = client
		c.registryLookup = client
		c.resolver = client
		c.sessions = client
		c.setSystemID = client.SetScaleSetID
		if v, ok := client.(scaleSetVerifier); ok {
			c.verifier = v
		}
	}
	return c
}

// SetRunnerRegistry overrides the authoritative runner-registration lookup.
// It is used by tests; production wiring happens in newController.
func (c *Controller) SetRunnerRegistry(r RunnerRegistry) { c.registryLookup = r }

// SetJITProvider overrides the JIT config provider (used by tests).
func (c *Controller) SetJITProvider(p JITConfigProvider) { c.jit = p }

// ID returns the stable local scale set ID.
func (c *Controller) ID() string { return c.ss.ID }

// ScaleSetID returns the resolved remote scale set ID (0 until resolved).
func (c *Controller) ScaleSetID() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.scaleSetID
}

// Tracked returns copies of the scale set's tracked runner records.
func (c *Controller) Tracked() map[string]reconcile.Runner { return c.tracker.All() }

// LastReconciliation returns the time of the last successful reconcile pass.
func (c *Controller) LastReconciliation() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastReconcil
}

// ScaleSetHealth reports the GitHub-side health of one scale set: whether
// its remote scale set is resolved and whether its message session polled
// successfully within sessionStaleAfter.
type ScaleSetHealth struct {
	Resolved bool   `json:"scale_set_resolved"`
	Session  bool   `json:"github_session"`
	Error    string `json:"error,omitempty"`
}

// Healthy reports whether the scale set can receive and serve jobs.
func (h ScaleSetHealth) Healthy() bool { return h.Resolved && h.Session }

// Health returns the scale set's GitHub-side health.
func (c *Controller) Health() ScaleSetHealth {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := ScaleSetHealth{
		Resolved: c.scaleSetID != 0,
		Session:  c.sessionOK && !c.sessionDown && !c.sessionLastOK.IsZero() && time.Since(c.sessionLastOK) <= sessionStaleAfter,
	}
	switch {
	case c.resolveError != "":
		h.Error = c.resolveError
	case c.sessionError != "" && !h.Session:
		h.Error = c.sessionError
	}
	return h
}

func (c *Controller) recordSessionPoll(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessionOK = err == nil
	if err == nil {
		c.sessionLastOK = time.Now()
	}
}

// observedSession records the outcome of every message-session poll for the
// github_session readiness signal. Cancellation during shutdown is not a
// session failure.
//
// It also makes the advertised capacity of every poll a fresh admission
// decision: the capacity sent (X-ScaleSetMaxCapacity) is the scheduler's
// latest advertisement, read and recorded as the outstanding poll's
// commitment atomically with every scheduling pass (beginPoll, under the
// admission coordinator), instead of the value the listener loaded
// earlier.
type observedSession struct {
	listener.Client
	ctrl *Controller
	gen  uint64
}

func (s *observedSession) GetMessage(ctx context.Context, lastMessageID, _ int) (*scaleset.RunnerScaleSetMessage, error) {
	capacity := s.ctrl.beginPoll()
	msg, err := s.Client.GetMessage(ctx, lastMessageID, capacity)
	if err == nil && msg != nil {
		s.ctrl.pollDelivered()
	} else {
		s.ctrl.endPoll()
	}
	if err == nil || !errors.Is(err, context.Canceled) {
		s.ctrl.recordSessionPoll(err)
	}
	return msg, err
}

// ShutdownRequested reports whether graceful shutdown has begun.
func (c *Controller) ShutdownRequested() bool { return c.mgr.ShutdownRequested() }

// setDockerOK records the outcome of a Docker operation (a global signal:
// the daemon is shared).
func (c *Controller) setDockerOK(ok bool) { c.mgr.setDockerOK(ok) }

// retryState is the bounded retry schedule of one pending removal.
type retryState struct {
	attempts int
	next     time.Time
}

// defaultReconcileInterval is how often the event loop reconciles Docker
// state, pending cleanup and desired capacity independent of GitHub
// messages.
const defaultReconcileInterval = 30 * time.Second

// failedRecordRetention is how long failed runner records are kept for
// observability before being garbage-collected.
const failedRecordRetention = 10 * time.Minute

// exitedGrace bounds how long reconciliation defers cleanup of a runner
// tracked as running whose container exited, waiting for a GitHub completion
// event that may be delayed or lost. A container that exited cannot execute
// a job, so the cleanup is safe once the grace expires.
const exitedGrace = 2 * time.Minute

// statusCheckInterval is the minimum time between authoritative GitHub
// status lookups for the same runner.
const statusCheckInterval = 15 * time.Second

// maxDeregisterAttempts bounds identity deregistration retries. GitHub also
// expires offline ephemeral identities on its own; this only speeds it up.
const maxDeregisterAttempts = 8

// sessionStaleAfter bounds how long the GitHub message session may go
// without a successful poll before readiness drops (a long poll returns
// within about a minute even without messages).
const sessionStaleAfter = 3 * time.Minute

// githubCallTimeout bounds one GitHub API call made from the event loop
// (JIT configuration, deregistration, job acquisition) so a slow GitHub
// scope delays the shared loop by a bounded amount.
const githubCallTimeout = 30 * time.Second

// githubDegradedFor is how long a scale set's GitHub calls are suspended
// after one timed out. Suspended status lookups count as failed lookups
// (nothing is inferred, no runner is removed).
const githubDegradedFor = 30 * time.Second

// Docker call bounds for event-loop operations.
const (
	dockerListTimeout   = 30 * time.Second
	dockerCreateTimeout = 2 * time.Minute
	dockerRemoveTimeout = time.Minute
)

// ambiguousCreateHold is how long the reservation of an ambiguous container
// creation is held when no container carrying its runner name is found.
// The Docker client cancels the HTTP request when its deadline expires, but
// the daemon does not abort or roll back a creation already in progress
// (moby continues the handler after the client disconnected), so a
// container can appear after the failed call returned - and after a
// controller restart. Definitive absence cannot be established from the
// client side: the reservation is released only after this window AND at
// least minAbsentObservations consecutive complete inventories without the
// container.
//
// The release is a deliberate trade-off, NOT proof of absence: holding
// forever would turn every creation that never materialises into a
// permanently lost slot (held across restarts too). Residual risk: a daemon
// still processing the request after the window creates the container
// after its slot was reused, and capacity is exceeded temporarily. Such a
// late container is adopted through its labels (re-attached to its failed
// record, else adopted as untracked), counted against both limits (which
// pauses provisioning and new admission while over capacity), reported
// (scale_set_late_creations_total and a warning), and removed by the normal
// paths: its identity was deregistered at release, so it never becomes
// ready and is retired after the registration timeout, or removed once it
// exits.
const ambiguousCreateHold = 2 * dockerCreateTimeout

// minAbsentObservations is the number of consecutive complete Docker
// inventories that must not contain an ambiguous creation's container.
const minAbsentObservations = 2

// githubDegraded reports whether this scale set's GitHub calls are
// suspended after a recent timeout, or its maintenance budget for the
// current event-loop operation is spent.
func (c *Controller) githubDegraded() bool {
	if time.Now().Before(c.githubDegradedUntil) {
		return true
	}
	return c.mgr.githubPassBudget > 0 && c.passSpent >= c.mgr.githubPassBudget
}

// startPass resets the per-operation GitHub budget.
func (c *Controller) startPass() { c.passSpent = 0 }

// spend charges a maintenance GitHub call to the pass budget.
func (c *Controller) spend(start time.Time) { c.passSpent += time.Since(start) }

// noteGitHubError suspends further GitHub calls of this scale set for
// githubDegradedFor when err is a timeout.
func (c *Controller) noteGitHubError(err error) {
	if errors.Is(err, context.DeadlineExceeded) {
		c.githubDegradedUntil = time.Now().Add(githubDegradedFor)
		c.logger.Warn("GitHub call timed out; suspending this scale set's GitHub calls briefly so other scale sets are not delayed",
			slog.String("for", githubDegradedFor.String()))
	}
}

// tick performs one continuous reconciliation pass for this scale set,
// independent of GitHub job messages:
//   - Docker state: exited/crashed/vanished runners, ambiguous creations and
//     untracked managed containers (reconcileDocker);
//   - pending cleanup: every cleaning record is retried on a bounded
//     per-runner schedule, including containers that are still running;
//   - timers: idle timeout, maximum lifetime, failed-record retention;
//   - surplus idle runners from the last authoritative statistics.
//
// Scale-up is decided afterwards by the Manager's global scheduler, so
// failed provisioning is retried without waiting for a new GitHub message.
//
// managed is this scale set's share of the pass's shared Docker inventory;
// inventoryOK=false means the inventory could not be taken, in which case
// Docker state is not reconciled (nothing is inferred from a missing
// listing; existing runners are preserved).
func (c *Controller) tick(ctx context.Context, managed []container.Summary, inventoryOK bool) {
	if c.ShutdownRequested() {
		return
	}
	c.startPass()
	if !inventoryOK {
		c.metrics.IncReconcileFailure()
	} else if err := c.reconcileDocker(ctx, managed); err != nil {
		c.metrics.IncReconcileFailure()
		c.logger.Warn("periodic reconciliation failed",
			"error", c.registry.RedactError(err).Error())
	} else {
		c.markReconciled()
	}
	c.retryCleanup(ctx)
	c.reapExpired(ctx)
	c.retryDeregistrations(ctx)
	if stats := c.statistics(); stats != nil {
		c.retireSurplus(ctx, stats.TotalAssignedJobs)
	}
}

// reconcileDocker reconciles tracked runners against actual Docker state:
//   - runners whose containers exited are cleaned up (except runners tracked
//     as running, whose completion event is authoritative);
//   - runners whose containers vanished are dropped;
//   - records without a container (ambiguous creations, failed records) are
//     re-attached to a container carrying their runner-name label, or, for
//     ambiguous creations, confirmed absent and marked failed;
//   - managed containers without a tracker record are adopted (running ones
//     as unknown, exited ones removed).
//
// Unknown runners are never resolved from container age or start time: only
// GitHub's authoritative runner status (observeRunner), job events or a
// confirmed container exit change their phase.
func (c *Controller) reconcileDocker(ctx context.Context, managed []container.Summary) error {
	byID := make(map[string]container.Summary, len(managed))
	byName := make(map[string]container.Summary, len(managed))
	for _, summary := range managed {
		byID[summary.ID] = summary
		if name := summary.Labels[docker.LabelRunner]; name != "" {
			byName[name] = summary
		}
	}

	// Containers acted on for a tracked record in this pass; the adoption
	// loop below must not act on them again.
	handled := make(map[string]bool, len(managed))
	for name, r := range c.tracker.All() {
		if r.ContainerID == "" {
			c.reconcileContainerless(ctx, r, byName)
			if s, ok := byName[name]; ok {
				handled[s.ID] = true
			}
			continue
		}
		handled[r.ContainerID] = true

		summary, found := byID[r.ContainerID]
		if !found {
			// Container is gone (deleted externally, or removed by a
			// previous pass whose confirmation was lost): removal is
			// confirmed, release the record and the identity it may have
			// left registered.
			c.logger.Info("reconciliation: tracked runner container vanished; releasing record",
				slog.String("runner", name))
			c.forget(name)
			if !r.Completed && !r.Deregistered {
				c.releaseIdentity(ctx, name)
			}
			continue
		}

		if summary.State == stateRunning {
			// Resolve unconfirmed and unknown runners from GitHub's
			// authoritative status: a started container (or an existing
			// runner identity) is not proof of readiness.
			c.observeRunner(ctx, name)
			continue
		}
		switch r.Phase {
		case reconcile.PhaseRunning:
			// A runner tracked as running whose container exited may be
			// executing a legitimate job whose completion event has not been
			// delivered yet; the completion path is the authoritative
			// remover. But the event may never arrive (lost message, session
			// gap), so the wait is BOUNDED: the exit is timestamped once and
			// the runner is cleaned up after exitedGrace without a completion
			// event. A container that exited cannot execute a job anymore, so
			// cleaning it up cannot terminate work.
			c.tracker.ObserveExit(name, time.Now())
			if c.tracker.ExitGraceExpired(name, exitedGrace, time.Now()) {
				c.logger.Warn("reconciliation: running runner container exited and the completion grace expired without a job completion event; removing",
					slog.String("runner", name))
				c.attemptRemoval(ctx, name)
			} else {
				c.logger.Warn("reconciliation: running runner container exited; deferring removal until job completion is delivered",
					slog.String("runner", name))
			}
			continue
		case reconcile.PhaseCleaning:
			continue // retried by retryCleanup on its own schedule
		}

		// Container exited (crash, OOM, daemon restart) without any GitHub
		// job event: clean it up and release capacity once removal is
		// confirmed.
		c.logger.Info("reconciliation: runner container exited; removing",
			slog.String("runner", name),
			slog.String("phase", r.Phase.String()),
			slog.String("state", string(summary.State))) //nolint:unconvert // SDK string type
		c.attemptRemoval(ctx, name)
	}

	// Adopt managed containers not covered by any tracker record.
	for _, summary := range managed {
		name := summary.Labels[docker.LabelRunner]
		if name == "" {
			name = fmt.Sprintf("recovered-%s", shortID(summary.ID))
		}
		if _, tracked := c.tracker.Get(name); tracked || handled[summary.ID] {
			continue
		}
		if summary.State != stateRunning {
			c.logger.Info("reconciliation: removing untracked stale container",
				slog.String("container", shortID(summary.ID)))
			if err := c.removeContainer(ctx, summary.ID); err != nil {
				c.logger.Error("reconciliation: failed to remove stale container; retaining for retry",
					slog.String("container", shortID(summary.ID)),
					slog.String("error", c.registry.RedactError(err).Error()))
				_ = c.tracker.Recover(name, summary.ID, reconcile.PhaseCleaning, time.Time{})
				c.scheduleCleanupRetry(name)
				c.persist(name)
				continue
			}
			c.releaseIdentity(ctx, summary.Labels[docker.LabelRunner])
			continue
		}
		started, err := c.provision.StartedAt(ctx, summary.ID)
		if err != nil {
			started = time.Time{}
		}
		c.logger.Info("reconciliation: adopting untracked running container as unknown",
			slog.String("runner", name),
			slog.String("container", shortID(summary.ID)))
		_ = c.tracker.Recover(name, summary.ID, reconcile.PhaseUnknown, started)
		c.persist(name)
	}

	return c.store.Flush()
}

// reconcileContainerless resolves a record that has no container ID. All
// provisioning runs inside the event loop, so a provisioning record seen
// here is an ambiguous creation whose Docker response was lost or failed
// without an ID. A container carrying the runner-name label proves it was
// created; its absence confirms it was not.
func (c *Controller) reconcileContainerless(ctx context.Context, r reconcile.Runner, byName map[string]container.Summary) {
	if r.Phase != reconcile.PhaseProvisioning && r.Phase != reconcile.PhaseFailed {
		return
	}
	summary, found := byName[r.Name]
	if !found {
		if r.Phase == reconcile.PhaseProvisioning {
			// One immediate listing without the container is not proof of
			// absence (see ambiguousCreateHold): hold the reservation.
			now := time.Now()
			absent := c.tracker.ObserveAbsent(r.Name, now)
			if absent < minAbsentObservations || now.Sub(c.tracker.AmbiguousSince(r.Name)) < ambiguousCreateHold {
				c.logger.Info("reconciliation: ambiguous creation not visible yet; holding its capacity",
					slog.String("runner", r.Name), slog.Int("absent_observations", absent))
				return
			}
			c.logger.Info("reconciliation: ambiguous creation confirmed absent; releasing capacity",
				slog.String("runner", r.Name), slog.Int("absent_observations", absent))
			if err := c.tracker.Move(r.Name, reconcile.PhaseFailed); err == nil {
				c.persist(r.Name)
			}
			// The JIT configuration created an (offline) identity before
			// the creation attempt; no container runs it.
			c.releaseIdentity(ctx, r.Name)
		}
		return
	}

	if r.Phase == reconcile.PhaseFailed && !r.AmbiguousSince.IsZero() {
		// The residual risk of the bounded hold (ambiguousCreateHold): the
		// daemon completed the creation after the reservation was released,
		// so capacity may be exceeded until this container is gone.
		c.metrics.IncLateCreation()
		c.logger.Warn("reconciliation: container of an ambiguous creation appeared after its capacity reservation was released; adopting and counting it (capacity may exceed the limit until it is removed)",
			slog.String("runner", r.Name),
			slog.String("container", shortID(summary.ID)),
			slog.String("ambiguous_for", time.Since(r.AmbiguousSince).Round(time.Second).String()))
	}
	started := time.Time{}
	if summary.State == stateRunning {
		if t, err := c.provision.StartedAt(ctx, summary.ID); err == nil {
			started = t
		}
	}
	if err := c.tracker.SetContainer(r.Name, summary.ID, started); err != nil {
		return
	}
	if summary.State != stateRunning {
		c.logger.Info("reconciliation: container found for ambiguous creation is not running; removing",
			slog.String("runner", r.Name),
			slog.String("container", shortID(summary.ID)))
		c.attemptRemoval(ctx, r.Name)
		return
	}
	// The runner may already have registered and accepted a job; track it
	// conservatively as unknown so it is never removed by inference. It is
	// unconfirmed (the registration lookup could not run for it), so the
	// registration-timeout reaper may still reap it if GitHub never
	// reports it registered.
	if err := c.tracker.Move(r.Name, reconcile.PhaseUnknown); err != nil {
		c.logger.Warn("reconciliation: lifecycle transition rejected",
			slog.String("runner", r.Name), slog.String("error", err.Error()))
		return
	}
	c.logger.Info("reconciliation: container found for ambiguous creation; tracking as unknown",
		slog.String("runner", r.Name),
		slog.String("container", shortID(summary.ID)))
	c.persist(r.Name)
}

// retryCleanup retries every pending removal whose retry time has come,
// whether or not its container is still running: once cleanup has been
// decided the container is stopped and removed.
func (c *Controller) retryCleanup(ctx context.Context) {
	now := time.Now()
	for name, r := range c.tracker.All() {
		if r.Phase != reconcile.PhaseCleaning {
			continue
		}
		if st, ok := c.cleanupRetry[name]; ok && now.Before(st.next) {
			continue
		}
		c.attemptRemoval(ctx, name)
	}
}

// handleMessage processes one poll result of this scale set inside the event
// loop. It must be idempotent: the listener redelivers a message when
// handling returns an error. Returning an error ends this scale set's
// session (the supervisor reconnects with backoff; other scale sets are not
// affected), so recoverable Docker failures are retried by reconciliation
// instead.
func (c *Controller) handleMessage(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	c.mu.Lock()
	gen := c.sessionGen
	c.mu.Unlock()
	return c.handleMessageGen(ctx, gen, msg)
}

// handleMessageGen is handleMessage for a message delivered by the session
// of generation gen. Messages of a superseded session never update demand
// and never acquire jobs (its session is closed); their job started and
// completed events are still facts about runners and are processed.
func (c *Controller) handleMessageGen(ctx context.Context, gen uint64, msg *scaleset.RunnerScaleSetMessage) error {
	if c.ShutdownRequested() {
		// Stop acquiring new work; redelivered messages will be requeued by
		// GitHub after the session closes.
		return nil
	}
	c.startPass()

	// Ending the delivered poll's commitment is an admission change.
	c.mgr.admission.lock()
	c.mu.Lock()
	current := gen == c.sessionGen
	if current {
		// The message's statistics now account the jobs GitHub assigned
		// against the delivering poll.
		c.messageProcessedLocked()
	}
	if current && msg != nil && msg.Statistics != nil {
		c.lastStats = msg.Statistics
		// The session is healthy once its (initial) statistics were
		// processed by the event loop.
		c.sessionOK = true
		c.sessionLastOK = time.Now()
	}
	stats := c.lastStats
	allowance := max(c.lastPolled, c.advertised)
	c.mu.Unlock()
	c.mgr.admission.unlock()
	if !current && msg != nil && msg.Statistics != nil {
		c.logger.Info("ignoring statistics of a superseded message session")
	}

	if msg == nil {
		// Long poll timeout with no activity: nothing to do beyond timers.
		// Reconciliation ticks keep converging on the last statistics.
		c.reapExpired(ctx)
		return c.store.Flush()
	}

	// Acquire jobs first so they are assigned as early as possible. If a
	// later step fails, the message is redelivered and AcquireJobs runs
	// again, which is safe: acquiring an already acquired job is a no-op.
	if len(msg.JobAvailableMessages) > 0 && current {
		requestIDs := c.admitOffers(msg, stats, allowance)
		if len(requestIDs) > 0 {
			if _, err := c.sessionAcquire(ctx, requestIDs); err != nil {
				c.metrics.IncGitHubFailure()
				return fmt.Errorf("failed to acquire jobs: %w", err)
			}
		}
	}

	for _, started := range msg.JobStartedMessages {
		c.handleJobStarted(started)
	}
	for _, completed := range msg.JobCompletedMessages {
		c.handleJobCompleted(ctx, completed)
	}

	if current && stats != nil {
		// TotalAssignedJobs is the authoritative demand statistic: per the
		// Scale Set SDK semantics it already includes jobs waiting for a
		// runner AND jobs already running (TotalAssignedJobs >=
		// TotalRunningJobs). Adding TotalRunningJobs would double-count
		// running work and over-provision.
		if err := c.scaleTo(ctx, stats.TotalAssignedJobs); err != nil {
			return err
		}
	}

	c.reapExpired(ctx)
	c.markReconciled()
	return c.store.Flush()
}

// admitOffers is the fresh admission decision taken before acquiring the
// jobs a message offers. GitHub assigns jobs against the advertised capacity
// and counts an offered job in TotalAssignedJobs before it is acquired
// (verified live), so offers normally lie within the capacity the
// delivering poll advertised. Offers beyond the scale set's current
// allowance (the larger of the poll's capacity and the latest
// advertisement) mean GitHub exceeded the advertised capacity; those are not
// acquired: declining leaves the job to GitHub, which cancels the
// assignment and requeues the job (README "Job Reassignment"), instead of
// holding an acquired job no runner slot was admitted for. The scale set
// must also still be admissible (resolved, not shutting down).
func (c *Controller) admitOffers(msg *scaleset.RunnerScaleSetMessage, stats *scaleset.RunnerScaleSetStatistic, allowance int) []int64 {
	offers := msg.JobAvailableMessages
	admit := len(offers)
	if c.scaleSetID == 0 {
		admit = 0
	} else if stats != nil && msg.Statistics != nil && stats.TotalAssignedJobs > allowance {
		admit = max(len(offers)-(stats.TotalAssignedJobs-allowance), 0)
	}
	if declined := len(offers) - admit; declined > 0 {
		c.metrics.AddDeclinedOffers(declined)
		c.logger.Warn("declining job offers beyond the admitted capacity; GitHub requeues them",
			slog.Int("offered", len(offers)),
			slog.Int("declined", declined),
			slog.Int("allowance", allowance))
	}
	ids := make([]int64, 0, admit)
	for _, job := range offers[:admit] {
		ids = append(ids, job.RunnerRequestID)
	}
	return ids
}

// statistics returns the last authoritative statistics.
func (c *Controller) statistics() *scaleset.RunnerScaleSetStatistic {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastStats
}

func (c *Controller) sessionAcquire(ctx context.Context, requestIDs []int64) ([]int64, error) {
	c.mu.Lock()
	session := c.session
	c.mu.Unlock()
	if session == nil {
		return nil, errors.New("message session not established")
	}
	ctx, cancel := context.WithTimeout(ctx, githubCallTimeout)
	defer cancel()
	return session.AcquireJobs(ctx, requestIDs)
}

// observeRunner resolves a runner whose readiness is not established
// (unconfirmed provisioning, or unknown after a restart or adoption) from
// GitHub's authoritative status. It is the only path to idle besides job
// events:
//   - online and not busy: registered and waiting -> idle (schedulable);
//   - busy: executing a job -> running (removed by its completion event);
//   - identity absent or offline: not connected; the observation starts or
//     continues the not-ready window that reapExpired bounds with
//     RUNNER_REGISTRATION_TIMEOUT;
//   - lookup failure: nothing is inferred and nothing is removed; the
//     not-ready window restarts (API unavailability is not evidence that the
//     runner stayed disconnected).
//
// Container age or start time is never used. Lookups are throttled per
// runner.
func (c *Controller) observeRunner(ctx context.Context, name string) {
	if c.registryLookup == nil {
		return
	}
	r, ok := c.tracker.Get(name)
	if !ok {
		return
	}
	unconfirmed := r.Phase == reconcile.PhaseProvisioning && !r.Registered
	if !unconfirmed && r.Phase != reconcile.PhaseUnknown {
		return
	}
	now := time.Now()
	if last, ok := c.statusChecks[name]; ok && now.Sub(last) < statusCheckInterval {
		return
	}
	c.statusChecks[name] = now
	if c.githubDegraded() {
		// A suspended lookup is a failed lookup: nothing is inferred and
		// the not-ready window restarts.
		c.tracker.RecordLookup(name, false, true, now)
		return
	}

	start := time.Now()
	st, err := c.registryLookup.RunnerStatus(ctx, name)
	c.spend(start)
	if err != nil {
		c.noteGitHubError(err)
		c.tracker.RecordLookup(name, false, true, now)
		c.metrics.IncGitHubFailure()
		c.logger.Warn("runner status lookup failed; state unchanged, retrying later",
			slog.String("runner", name),
			slog.String("error", c.registry.RedactError(err).Error()))
		return
	}
	switch {
	case st.Exists && st.Busy:
		c.tracker.RecordLookup(name, false, false, now)
		if err := c.tracker.MarkRunning(name, r.JobID); err != nil {
			c.logger.Warn("lifecycle transition rejected", slog.String("runner", name), slog.String("error", err.Error()))
			return
		}
		c.persist(name)
		c.logger.Info("GitHub reports runner busy; tracking as running",
			slog.String("runner", name), slog.String("previous_phase", r.Phase.String()))
	case st.Ready():
		c.tracker.RecordLookup(name, false, false, now)
		if err := c.tracker.MarkRegistered(name); err != nil {
			return
		}
		if err := c.tracker.Move(name, reconcile.PhaseIdle); err != nil {
			c.logger.Warn("lifecycle transition rejected", slog.String("runner", name), slog.String("error", err.Error()))
			return
		}
		c.persist(name)
		c.logger.Info("GitHub reports runner online and idle; now schedulable",
			slog.String("runner", name), slog.String("previous_phase", r.Phase.String()))
	default:
		c.tracker.RecordLookup(name, true, false, now)
		c.logger.Debug("runner not connected to GitHub yet",
			slog.String("runner", name),
			slog.Bool("identity_exists", st.Exists))
	}
}

// handleJobStarted records that a runner is executing a job. A job started
// on an unknown runner resolves its phase: GitHub confirms the runner is
// real and executing a job.
func (c *Controller) handleJobStarted(job *scaleset.JobStarted) {
	c.logger.Info("job started",
		slog.String("job_id", job.JobID),
		slog.String("runner", job.RunnerName),
	)
	if _, ok := c.tracker.Get(job.RunnerName); !ok {
		c.logger.Info("job started on untracked runner; skipping", slog.String("runner", job.RunnerName))
		return
	}
	if err := c.tracker.MarkRunning(job.RunnerName, job.JobID); err != nil {
		// Duplicate or out-of-order message: log and continue.
		c.logger.Warn("lifecycle transition rejected",
			slog.String("runner", job.RunnerName),
			slog.String("error", err.Error()))
		return
	}
	c.persist(job.RunnerName)
}

// handleJobCompleted removes the runner that executed a completed job.
// Cleanup is idempotent: a runner already in the cleaning phase (for example
// after a redelivered completion message) resumes removal. A failed removal
// leaves the record in cleaning, still holding capacity, and reconciliation
// retries it on a bounded schedule.
func (c *Controller) handleJobCompleted(ctx context.Context, job *scaleset.JobCompleted) {
	c.logger.Info("job completed",
		slog.String("job_id", job.JobID),
		slog.String("runner", job.RunnerName),
		slog.String("result", job.Result),
	)
	r, ok := c.tracker.Get(job.RunnerName)
	if !ok {
		c.logger.Info("job completed on untracked runner; nothing to remove", slog.String("runner", job.RunnerName))
		return
	}
	if r.Phase != reconcile.PhaseCleaning && c.metrics != nil {
		c.metrics.IncCompletedJob()
	}
	c.tracker.MarkCompleted(job.RunnerName)
	c.attemptRemoval(ctx, job.RunnerName)
}

// scaleTo retires surplus idle runners of this scale set against the desired
// count derived from authoritative GitHub statistics, then runs a global
// scheduling pass (Manager.schedule), which decides scale-up for every scale
// set against the global and per-scale-set limits. Scale-down is active: surplus idle runners are retired immediately
// while running jobs are always preserved.
func (c *Controller) scaleTo(ctx context.Context, assignedJobs int) error {
	c.retireSurplus(ctx, assignedJobs)
	return c.mgr.schedule(ctx)
}

// retireSurplus retires idle runners beyond the scale set's desired count.
// An idle runner is retired only after GitHub confirms it is not busy and
// it was withdrawn from scheduling (retireIdle). Running runners are never
// retired here.
func (c *Controller) retireSurplus(ctx context.Context, assignedJobs int) {
	desired := c.policyDesired(assignedJobs)
	attrs := []any{
		slog.Int("assigned_jobs", assignedJobs),
		slog.Int("desired", desired),
		slog.Int("physical", c.tracker.Physical()),
		slog.Int("in_flight", c.tracker.InFlight()),
		slog.Int("advertised", c.Advertised()),
	}
	if st := c.statistics(); st != nil {
		// Recorded as evidence of the service's admission semantics.
		attrs = append(attrs,
			slog.Int("available_jobs", st.TotalAvailableJobs),
			slog.Int("acquired_jobs", st.TotalAcquiredJobs),
			slog.Int("running_jobs", st.TotalRunningJobs))
	}
	c.logger.Info("capacity check", attrs...)
	for _, name := range c.tracker.SurplusIdle(desired) {
		if c.ShutdownRequested() {
			break
		}
		c.retireIdle(ctx, name, "surplus capacity")
	}
}

// yieldIdle withdraws up to n idle runners (oldest first) through the safe
// retirement path so that another scale set's waiting jobs can use the
// capacity, or so that physical capacity returns within a reduced global
// limit. It returns the number of runners removed.
func (c *Controller) yieldIdle(ctx context.Context, n int) int {
	removed := 0
	for _, name := range c.tracker.SurplusIdle(c.tracker.Physical() - n) {
		if c.ShutdownRequested() {
			break
		}
		if c.retireIdle(ctx, name, "capacity needed elsewhere") {
			removed++
		}
	}
	return removed
}

// inBackoff reports whether provisioning for this scale set is backing off
// after consecutive failures (bounded exponential backoff; the first
// success resets it).
func (c *Controller) inBackoff() (bool, int, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	failures := c.provisionFailures
	backoff := Backoff(failures)
	return failures > 0 && time.Since(c.lastProvisionFailure) < backoff, failures, backoff
}

// provisionOne provisions one runner granted by the global scheduler. It
// reports whether provisioning may continue for this scale set in the same
// pass (false after a failure). An error is returned only when the
// provisioning intent cannot be persisted (then nothing was created).
//
// A newly provisioned container is tracked as provisioning (not idle):
// container startup is not proof of GitHub registration. The runner becomes
// idle only when an authoritative registration lookup (or a job event)
// confirms it; the registration-timeout reaper removes runners that never
// confirm.
func (c *Controller) provisionOne(ctx context.Context) (bool, error) {
	name := c.tracker.NextRunnerName("runner")
	if err := c.tracker.Add(&reconcile.Runner{
		Name:      name,
		Phase:     reconcile.PhaseProvisioning,
		CreatedAt: time.Now(),
	}); err != nil {
		return false, err
	}
	c.persist(name)
	// The provisioning intent must be on disk before GitHub creates an
	// identity or Docker a container for it: after a crash in between,
	// recover() finds the record and releases what it left behind.
	// Without a durable intent provisioning stops (fail closed).
	if err := c.store.Flush(); err != nil {
		c.forget(name)
		c.mgr.stateWriteFailed(err)
		return false, fmt.Errorf("failed to persist provisioning intent: %w", err)
	}

	provisionStart := time.Now()
	jitCtx, cancel := context.WithTimeout(ctx, githubCallTimeout)
	jit, err := c.jit.GenerateJITConfig(jitCtx, c.scaleSetID, name)
	cancel()
	if err != nil {
		// No container can exist without a JIT configuration.
		c.noteGitHubError(err)
		c.failProvisioning(ctx, name, "", false, err)
		return false, nil
	}
	createCtx, cancel := context.WithTimeout(ctx, dockerCreateTimeout)
	containerID, err := c.provision.CreateRunner(createCtx, name, jit, "")
	cancel()
	if err != nil {
		// A definitive daemon rejection created nothing; anything else may
		// still produce a container (see ambiguousCreateHold).
		attempted := containerID != "" || !errors.Is(err, docker.ErrCreateRejected)
		c.failProvisioning(ctx, name, containerID, attempted, err)
		return false, nil
	}
	c.provisionSucceeded()
	c.setDockerOK(true)
	c.metrics.AddProvisionLatency(time.Since(provisionStart).Seconds())
	_ = c.tracker.SetContainer(name, containerID, time.Now())
	// Container startup is not proof of GitHub registration. The runner
	// stays in provisioning (still holding capacity) until an authoritative
	// registration lookup or a job event confirms it;
	// reconcileDocker/observeRunner drives that transition and reapExpired
	// reaps runners that never confirm within the registration timeout.
	c.persist(name)
	// Check GitHub right away (a new runner is normally still offline,
	// which starts its not-ready window); later reconciliation ticks
	// confirm readiness once GitHub reports it online. It holds capacity
	// until then.
	c.observeRunner(ctx, name)
	return true, nil
}

// failProvisioning records a provisioning failure. Capacity is released only
// once it is confirmed that no container exists:
//   - a known container ID (created but not started) is tracked in the
//     cleaning phase and removed with confirmation, retried until it is gone;
//   - a failed container creation without an ID is ambiguous (the daemon may
//     have created the container and the response was lost): the record
//     stays in provisioning, holding capacity, until reconciliation either
//     finds the container through its ownership labels or confirms it absent;
//   - a failure before any creation attempt (JIT configuration) holds no
//     container and is marked failed immediately. The failure is ambiguous
//     for GitHub, though: the service may have created the identity before
//     the request timed out or its response was lost, so the identity is
//     released (a no-op when GitHub reports it absent).
//
// Consecutive failures drive the bounded exponential-backoff retry budget.
func (c *Controller) failProvisioning(ctx context.Context, name, containerID string, createAttempted bool, err error) {
	c.mu.Lock()
	c.provisionFailures++
	c.lastProvisionFailure = time.Now()
	failures := c.provisionFailures
	c.mu.Unlock()
	c.metrics.IncFailedStart()
	c.logger.Error("runner provisioning failed",
		slog.String("runner", name),
		slog.Bool("container_created", containerID != ""),
		slog.Int("consecutive_failures", failures),
		slog.String("error", c.registry.RedactError(err).Error()))

	switch {
	case containerID != "":
		_ = c.tracker.SetContainer(name, containerID, time.Time{})
		c.attemptRemoval(ctx, name)
	case createAttempted:
		c.logger.Warn("runner creation outcome ambiguous; holding capacity until reconciliation confirms whether a container exists",
			slog.String("runner", name), slog.String("hold", ambiguousCreateHold.String()))
		c.tracker.MarkAmbiguous(name, time.Now())
		c.persist(name)
	default:
		if mvErr := c.tracker.Move(name, reconcile.PhaseFailed); mvErr != nil {
			c.logger.Warn("failed to mark runner failed",
				slog.String("runner", name),
				slog.String("error", mvErr.Error()))
		}
		c.persist(name)
		c.releaseIdentity(ctx, name)
	}
}

// provisionSucceeded records a successful provision and resets the
// consecutive failure counter.
func (c *Controller) provisionSucceeded() {
	c.mu.Lock()
	c.provisionFailures = 0
	c.mu.Unlock()
}

func (c *Controller) policyDesired(assignedJobs int) int {
	policy := reconcile.CapacityPolicy{
		MaxRunners:     c.ss.MaxRunners,
		MinIdleRunners: c.ss.MinIdleRunners,
	}
	return policy.TotalDesired(assignedJobs)
}

// reapExpired removes idle runners past the idle timeout and runners past
// the maximum lifetime. Runners whose phase is unknown are never removed by
// timers: their state must be confirmed first. Running runners are never
// removed by timers either. Idle runners are retired only through
// retireIdle, which revalidates GitHub's status first.
func (c *Controller) reapExpired(ctx context.Context) {
	now := time.Now()
	for _, name := range c.tracker.ExpireIdle(c.ss.IdleTimeout, now) {
		c.retireIdle(ctx, name, "idle timeout")
	}
	for _, name := range c.tracker.ExpireLifetime(c.ss.MaxLifetime, now) {
		r, ok := c.tracker.Get(name)
		if !ok {
			continue
		}
		if r.Phase == reconcile.PhaseRunning {
			// Do not kill healthy running jobs on a lifetime timer; log for
			// operators and skip. The job completion path removes it.
			c.logger.Warn("runner exceeded max lifetime while running; deferring removal until job completes",
				slog.String("runner", name))
			continue
		}
		c.retireIdle(ctx, name, "maximum lifetime")
	}
	if c.registryLookup != nil {
		// Authoritative path: GitHub reported the runner not connected (its
		// identity absent or offline) and not busy, continuously for longer
		// than the registration timeout, with no failed lookup since (a
		// failed lookup restarts the window). Such a runner cannot be
		// executing a job. This covers failed registration, expired JIT
		// configurations, and unknown runners after a restart whose process
		// never reconnected. The removal additionally requires a FRESH
		// authoritative offline/absent observation (retireNotReady).
		for _, name := range c.tracker.NotReadyExpired(c.ss.RegistrationTimeout, now) {
			c.retireNotReady(ctx, name)
		}
	} else {
		// No authoritative status source: reap unconfirmed provisioning
		// runners by age alone. Unknown runners are never reaped here.
		for _, name := range c.tracker.RegistrationTimeoutExceeded(c.ss.RegistrationTimeout, now) {
			r, ok := c.tracker.Get(name)
			if !ok || r.ContainerID == "" {
				// Containerless provisioning records are ambiguous creations;
				// reconcileDocker resolves them against ownership labels.
				continue
			}
			c.logger.Warn("runner exceeded registration timeout without confirmed GitHub registration; removing",
				slog.String("runner", name),
				slog.String("phase", r.Phase.String()))
			c.attemptRemoval(ctx, name)
		}
	}
	// Garbage-collect failed records past the retention window so the
	// tracker cannot grow without bound. Failed records hold no container.
	for _, name := range c.tracker.ExpireFailed(failedRecordRetention, now) {
		c.forget(name)
	}
}

// attemptRemoval moves a runner to cleaning (persisted) and removes its
// container. The record, and the capacity it holds, is released only after
// the provisioner confirms the container is gone (Remove treats "not found"
// as confirmation). On failure the record stays in cleaning and a bounded
// per-runner retry is scheduled for reconciliation. It reports whether the
// runner was removed.
func (c *Controller) attemptRemoval(ctx context.Context, name string) bool {
	r, ok := c.tracker.Get(name)
	if !ok {
		return true
	}
	if r.Phase != reconcile.PhaseCleaning {
		if err := c.tracker.Move(name, reconcile.PhaseCleaning); err != nil {
			c.logger.Warn("lifecycle transition rejected", slog.String("runner", name), slog.String("error", err.Error()))
			return false
		}
		c.persist(name)
		c.flushIntent(name, "cleanup")
	}
	if r.ContainerID != "" {
		removeCtx, cancel := context.WithTimeout(ctx, dockerRemoveTimeout)
		err := c.removeContainer(removeCtx, r.ContainerID)
		cancel()
		if err != nil {
			c.metrics.IncCleanupFailure()
			delay := c.scheduleCleanupRetry(name)
			c.logger.Error("failed to remove runner container; will retry",
				slog.String("runner", name),
				slog.String("retry_in", delay.String()),
				slog.String("error", c.registry.RedactError(err).Error()))
			return false
		}
		c.setDockerOK(true)
	}
	c.forget(name)
	// The container is confirmed gone, so the runner process cannot be
	// executing anything. Unless GitHub reported its job completed (the
	// ephemeral runner then deregisters itself) or the identity was already
	// withdrawn before removal, it may remain registered (offline).
	if !r.Completed && !r.Deregistered {
		c.releaseIdentity(ctx, name)
	}
	return true
}

// retireIdle removes an idle runner selected by the idle timeout, the
// maximum lifetime or surplus-capacity scale-down. The local idle phase may
// be stale: GitHub can assign a job at any moment and the job started event
// may be delayed. The runner is therefore removed only when
//
//  1. a fresh GitHub status lookup succeeds and reports it NOT busy (a busy
//     runner is tracked as running; a failed lookup preserves it), and
//  2. it was withdrawn from scheduling by deregistering its identity, which
//     GitHub refuses (ErrRunnerBusy) while a job is assigned to or running on
//     it; once the identity is gone no job can be assigned to it.
//
// Uncertain runners are preserved and retried on a later pass. Without an
// authoritative status source the runner is preserved. It reports whether
// the runner was removed.
func (c *Controller) retireIdle(ctx context.Context, name, reason string) bool {
	r, ok := c.tracker.Get(name)
	if !ok || r.Phase != reconcile.PhaseIdle {
		return false
	}
	if c.registryLookup == nil || c.scaleSetID == 0 {
		c.logger.Warn("cannot confirm idle runner is not busy without a GitHub status source; preserving",
			slog.String("runner", name), slog.String("reason", reason))
		return false
	}
	if !c.retireAttemptDue(name) || c.githubDegraded() {
		return false
	}
	now := time.Now()
	st, err := c.registryLookup.RunnerStatus(ctx, name)
	c.spend(now)
	if err != nil {
		c.noteGitHubError(err)
		c.tracker.RecordLookup(name, false, true, now)
		c.metrics.IncGitHubFailure()
		c.logger.Warn("runner status unavailable; idle runner preserved, retrying later",
			slog.String("runner", name), slog.String("reason", reason),
			slog.String("error", c.registry.RedactError(err).Error()))
		return false
	}
	c.tracker.RecordLookup(name, !st.Busy && !st.Online, false, now)
	if st.Busy {
		c.markBusy(name, r, "GitHub reports runner busy; retirement cancelled (job started event not delivered yet)")
		return false
	}
	c.logger.Info("retiring idle runner",
		slog.String("runner", name), slog.String("reason", reason),
		slog.Bool("online", st.Online), slog.Bool("identity_exists", st.Exists))
	return c.withdrawAndRemove(ctx, name)
}

// retireNotReady removes an unconfirmed provisioning or unknown runner whose
// continuous not-ready window exceeded RUNNER_REGISTRATION_TIMEOUT, but only
// after a FRESH authoritative lookup still reports it offline or absent and
// not busy. A lookup failure restarts the window and preserves the runner;
// a runner now online or busy is resolved by observeRunner instead. It
// reports whether the runner was removed.
func (c *Controller) retireNotReady(ctx context.Context, name string) bool {
	if !c.retireAttemptDue(name) {
		return false
	}
	delete(c.statusChecks, name) // force a fresh lookup
	c.observeRunner(ctx, name)
	now := time.Now()
	if !slices.Contains(c.tracker.NotReadyExpired(c.ss.RegistrationTimeout, now), name) {
		return false
	}
	r, _ := c.tracker.Get(name)
	c.logger.Warn("GitHub reports runner not connected beyond the registration timeout; removing",
		slog.String("runner", name),
		slog.String("phase", r.Phase.String()))
	return c.withdrawAndRemove(ctx, name)
}

// retireAttemptDue throttles retirement attempts per runner: each attempt
// performs fresh GitHub calls, and a preserved runner is retried on later
// passes.
func (c *Controller) retireAttemptDue(name string) bool {
	now := time.Now()
	if last, ok := c.retireChecks[name]; ok && now.Sub(last) < statusCheckInterval {
		return false
	}
	c.retireChecks[name] = now
	return true
}

// withdrawAndRemove withdraws a runner from GitHub scheduling by
// deregistering its identity (scoped to this scale set) and removes its
// container only once the withdrawal succeeded. GitHub refusing the removal
// because a job is assigned or running preserves the runner as running;
// any other failure preserves it for a later attempt.
func (c *Controller) withdrawAndRemove(ctx context.Context, name string) bool {
	r, ok := c.tracker.Get(name)
	if !ok || c.githubDegraded() {
		return false
	}
	scaleSetID := c.deregistrationScaleSetID()
	if scaleSetID == 0 {
		// The ownership context is uncertain (remote scale set not
		// resolved): never withdraw an identity; preserve the runner.
		return false
	}
	deregCtx, cancel := context.WithTimeout(ctx, githubCallTimeout)
	start := time.Now()
	_, err := c.registryLookup.DeregisterRunner(deregCtx, name, scaleSetID)
	c.spend(start)
	cancel()
	switch {
	case err == nil:
		c.tracker.MarkDeregistered(name)
	case errors.Is(err, gh.ErrRunnerBusy):
		c.markBusy(name, r, "GitHub refused to withdraw runner because a job is assigned or running; preserving")
		return false
	case errors.Is(err, gh.ErrRunnerNotOwned):
		c.logger.Error("runner identity is not owned by this scale set; preserving runner",
			slog.String("runner", name), slog.String("error", c.registry.RedactError(err).Error()))
		return false
	default:
		c.noteGitHubError(err)
		c.metrics.IncGitHubFailure()
		c.logger.Warn("failed to withdraw runner from scheduling; preserving, retrying later",
			slog.String("runner", name), slog.String("error", c.registry.RedactError(err).Error()))
		return false
	}
	return c.attemptRemoval(ctx, name)
}

// markBusy tracks a runner GitHub reports busy as running, so neither timers
// nor scale-down remove it; its job completion event removes it.
func (c *Controller) markBusy(name string, r reconcile.Runner, msg string) {
	if err := c.tracker.MarkRunning(name, r.JobID); err != nil {
		c.logger.Warn("lifecycle transition rejected", slog.String("runner", name), slog.String("error", err.Error()))
		return
	}
	c.persist(name)
	c.logger.Info(msg, slog.String("runner", name), slog.String("previous_phase", r.Phase.String()))
}

// releaseIdentity is the single path that deregisters the GitHub identity of
// a runner whose container is confirmed gone (removed, deleted externally,
// missing at startup) or never existed, when no job completion was reported.
// Ownership is validated by DeregisterRunner (only identities of this scale
// set are removed). The pending attempt is persisted so a restart resumes
// it, and transient failures are retried on a bounded schedule. Empty names
// (containers without a runner-name label) have no identity to release.
// Until the scale set's remote ID is resolved (its GitHub side may be
// unavailable) the deregistration stays pending and is attempted once it is.
func (c *Controller) releaseIdentity(ctx context.Context, name string) {
	if name == "" || c.registryLookup == nil {
		return
	}
	if _, pending := c.pendingDeregister[name]; !pending {
		c.pendingDeregister[name] = retryState{}
	}
	c.store.AddPendingDeregistration(name)
	c.flushIntent(name, "identity deregistration")
	if c.deregistrationScaleSetID() == 0 {
		return
	}
	c.deregister(ctx, name)
}

// deregistrationScaleSetID is the remote scale set identities are
// deregistered against: the resolved one, else one GitHub definitively
// reported deleted or replaced (its leftover identities are verified by
// GitHub to belong to it before removal). 0 while the ownership context is
// uncertain (not resolved yet at startup): deregistrations stay pending.
func (c *Controller) deregistrationScaleSetID() int {
	if c.scaleSetID != 0 {
		return c.scaleSetID
	}
	return c.invalidatedID
}

// deregister removes the GitHub identity of a runner whose container is
// confirmed gone. Absent identities and identities owned by another scale
// set end the attempt; transient failures are retried on a bounded schedule.
func (c *Controller) deregister(ctx context.Context, name string) {
	if c.githubDegraded() {
		return
	}
	deregCtx, cancel := context.WithTimeout(ctx, githubCallTimeout)
	start := time.Now()
	removed, err := c.registryLookup.DeregisterRunner(deregCtx, name, c.deregistrationScaleSetID())
	c.spend(start)
	cancel()
	switch {
	case err == nil:
		c.endDeregistration(name)
		if removed {
			c.logger.Info("deregistered runner identity from GitHub", slog.String("runner", name))
		}
	case errors.Is(err, gh.ErrRunnerNotOwned):
		c.endDeregistration(name)
		c.logger.Error("runner identity is not owned by this scale set; not deregistering",
			slog.String("runner", name), slog.String("error", c.registry.RedactError(err).Error()))
	default:
		c.noteGitHubError(err)
		st := c.pendingDeregister[name]
		st.attempts++
		if st.attempts >= maxDeregisterAttempts {
			c.endDeregistration(name)
			c.logger.Warn("giving up deregistering runner identity; GitHub expires offline ephemeral runners on its own",
				slog.String("runner", name), slog.String("error", c.registry.RedactError(err).Error()))
			return
		}
		st.next = time.Now().Add(Backoff(st.attempts))
		c.pendingDeregister[name] = st
		c.metrics.IncGitHubFailure()
		c.logger.Warn("runner identity deregistration failed; will retry",
			slog.String("runner", name), slog.String("error", c.registry.RedactError(err).Error()))
	}
}

// endDeregistration drops a pending deregistration from memory and from the
// state store.
func (c *Controller) endDeregistration(name string) {
	delete(c.pendingDeregister, name)
	c.store.RemovePendingDeregistration(name)
}

// retryDeregistrations retries pending identity deregistrations whose retry
// time has come.
func (c *Controller) retryDeregistrations(ctx context.Context) {
	if c.registryLookup == nil || c.deregistrationScaleSetID() == 0 {
		return
	}
	now := time.Now()
	for name, st := range c.pendingDeregister {
		if now.Before(st.next) {
			continue
		}
		c.deregister(ctx, name)
	}
}

// scheduleCleanupRetry records a failed removal attempt and returns the
// delay before the next one (bounded exponential backoff with jitter).
func (c *Controller) scheduleCleanupRetry(name string) time.Duration {
	st := c.cleanupRetry[name]
	st.attempts++
	d := Backoff(st.attempts)
	st.next = time.Now().Add(d)
	c.cleanupRetry[name] = st
	return d
}

// forget drops a runner whose container is confirmed gone.
func (c *Controller) forget(name string) {
	delete(c.cleanupRetry, name)
	delete(c.statusChecks, name)
	delete(c.retireChecks, name)
	c.tracker.Remove(name)
	c.store.Delete(name)
}

// flushIntent writes a cleanup intent to disk before the side effect it
// announces. Cleanup is classified safe to proceed when the write fails
// (see docs/architecture.md "State persistence failure policy"): it only
// removes resources, removal and deregistration are idempotent and
// ownership-checked, and the record last written to disk still references
// the runner, so recover() re-derives the cleanup from Docker inventory
// after a crash. The failure marks persistent state unhealthy at once,
// which blocks new provisioning until a write succeeds again.
func (c *Controller) flushIntent(name, intent string) {
	if err := c.store.Flush(); err != nil {
		c.mgr.stateWriteFailed(err)
		c.logger.Warn("failed to persist intent before acting; proceeding with this cleanup (classified safe) and blocking provisioning until state is writable",
			slog.String("runner", name),
			slog.String("intent", intent),
			slog.String("error", c.registry.RedactError(err).Error()))
		return
	}
	c.mgr.setStateOK(true)
}

// removeContainer removes a container of this scale set and records the
// confirmed removal for the pass's capacity accounting.
func (c *Controller) removeContainer(ctx context.Context, id string) error {
	if err := c.provision.Remove(ctx, id); err != nil {
		return err
	}
	c.mgr.noteRemoved(id)
	return nil
}

// persist writes the tracker's current view of a runner to the state store.
// Failed records hold no container and are not persisted.
func (c *Controller) persist(name string) {
	r, ok := c.tracker.Get(name)
	if !ok || r.Phase == reconcile.PhaseFailed {
		c.store.Delete(name)
		return
	}
	rec := state.RunnerRecord{
		Name:        r.Name,
		ContainerID: r.ContainerID,
		JobID:       r.JobID,
		Phase:       state.Phase(r.Phase.String()),
	}
	if !r.StartedAt.IsZero() {
		rec.StartedAt = r.StartedAt.UTC().Format(time.RFC3339)
	}
	c.store.Upsert(rec)
}

// recover performs restart reconciliation across three sources: GitHub
// runner/job state (via subsequent job events), actual Docker containers and
// persisted local state. Local state is a recovery aid, not the sole
// authoritative source.
//
// Decision rules:
//   - A persisted runner whose container no longer exists in Docker is
//     dropped from the tracker (stale record).
//   - A running container with a persisted running phase is preserved.
//   - A running container with no persisted running state is recovered as
//     PhaseUnknown, never idle: classifying it idle could let an
//     idle-timeout or shutdown path terminate a legitimate job. GitHub
//     delivers job events for runners it believes are active; those events
//     resolve the unknown phase. Unknown runners are never removed
//     automatically.
//   - Exited/dead containers owned by this instance are stale and removed;
//     if removal fails the record is retained for retry on the next pass.
//   - Where the container state cannot be determined, the container is
//     retained in the unknown phase and retried on the next pass.
//
// managed is this scale set's share of the startup Docker inventory. An
// unresolved provisioning record (an intent whose container creation may be
// in flight in the daemon, or whose response was lost before the restart)
// is NOT dropped because no container carries its name yet: it keeps its
// reservation as an ambiguous creation (see ambiguousCreateHold). Removal
// of exited containers requires verified ownership (docker.Owned); a
// container whose remote identity is not established yet stays tracked in
// cleaning and is removed once it is.
func (c *Controller) recover(ctx context.Context, managed []container.Summary) error {
	// Resume identity deregistrations left pending by the previous
	// incarnation; the first reconciliation tick retries them.
	for _, name := range c.store.PendingDeregistrations() {
		c.pendingDeregister[name] = retryState{}
	}

	// Index discovered containers by name and container ID.
	byName := make(map[string]container.Summary, len(managed))
	byID := make(map[string]container.Summary, len(managed))
	for _, summary := range managed {
		name := summary.Labels[docker.LabelRunner]
		if name != "" {
			byName[name] = summary
		}
		byID[summary.ID] = summary
	}

	// Containers acted on for a persisted record; the adoption loop below
	// must not act on them again.
	handled := make(map[string]bool, len(managed))

	// Reconcile persisted records against discovered containers.
	for _, rec := range c.store.Runners() {
		summary, found := byID[rec.ContainerID]
		if rec.ContainerID == "" {
			// A record without a container ID cannot be matched against
			// Docker. Fall back to the runner-name label so the actual
			// discovered container is not rejected.
			if s, ok := byName[rec.Name]; ok {
				summary, found = s, true
				rec.ContainerID = s.ID
			}
		}
		if !found && rec.ContainerID == "" && phaseFromState(rec.Phase) == reconcile.PhaseProvisioning {
			// Provisioning intent without a container: the creation outcome
			// is ambiguous across the restart. Hold its capacity.
			now := time.Now()
			if err := c.tracker.Add(&reconcile.Runner{Name: rec.Name, Phase: reconcile.PhaseProvisioning, CreatedAt: now}); err == nil {
				c.tracker.MarkAmbiguous(rec.Name, now)
			}
			c.logger.Info("unresolved provisioning intent found; holding its capacity until its creation is confirmed or definitively absent",
				slog.String("runner", rec.Name), slog.String("hold", ambiguousCreateHold.String()))
			continue
		}
		if !found {
			// The container is gone: drop the stale record and release the
			// identity it may have left registered.
			c.logger.Info("dropping stale state record; container no longer exists",
				slog.String("runner", rec.Name))
			c.forget(rec.Name)
			c.releaseIdentity(ctx, rec.Name)
			continue
		}

		handled[rec.ContainerID] = true

		// Validate the persisted phase against the actual container state.
		// A persisted idle record whose container has exited is stale; a
		// persisted record whose container is not running cannot be trusted.
		containerRunning := summary.State == stateRunning
		persistedPhase := phaseFromState(rec.Phase)
		if !containerRunning {
			c.logger.Info("persisted runner container is not running; cleaning up",
				slog.String("runner", rec.Name),
				slog.String("state", string(summary.State))) //nolint:unconvert // SDK string type
			if err := c.removeContainer(ctx, rec.ContainerID); err != nil {
				c.logger.Error("failed to remove non-running container; retaining for retry",
					slog.String("container", shortID(rec.ContainerID)),
					slog.String("error", c.registry.RedactError(err).Error()))
				_ = c.tracker.Recover(rec.Name, rec.ContainerID, reconcile.PhaseCleaning, time.Time{})
				c.scheduleCleanupRetry(rec.Name)
				c.persist(rec.Name)
				continue
			}
			c.forget(rec.Name)
			c.releaseIdentity(ctx, rec.Name)
			continue
		}

		// The container is running. Trust the persisted phase only when it
		// is consistent with what Docker can prove: running stays running;
		// cleaning resumes cleanup. A persisted idle record is NEVER trusted
		// across a restart: idle means "waiting for a job", which only
		// GitHub can confirm, and the confirmation may have been lost. It is
		// recovered as unknown unless a later authoritative registration
		// lookup or job event resolves it; unknown runners are never removed
		// by timers.
		phase := persistedPhase
		var started time.Time
		if rec.StartedAt != "" {
			started, _ = time.Parse(time.RFC3339, rec.StartedAt)
		}
		if phase == reconcile.PhaseIdle {
			phase = reconcile.PhaseUnknown
		}
		if phase == reconcile.PhaseProvisioning {
			// Provisioning never completed before the crash; the container
			// exists and is running, so its true state is unknown.
			phase = reconcile.PhaseUnknown
		}
		if err := c.tracker.Recover(rec.Name, rec.ContainerID, phase, started); err != nil {
			c.logger.Warn("state recovery conflict", slog.String("runner", rec.Name), slog.String("error", err.Error()))
			continue
		}
		if rec.JobID != "" {
			c.tracker.RestoreJob(rec.Name, rec.JobID)
		}
		c.persist(rec.Name)
	}

	// Adopt discovered containers not covered by persisted state.
	for _, summary := range managed {
		name := summary.Labels[docker.LabelRunner]
		containerID := summary.ID
		if name == "" {
			name = fmt.Sprintf("recovered-%s", shortID(containerID))
		}
		if _, tracked := c.tracker.Get(name); tracked || handled[containerID] {
			continue // already reconciled from persisted state above
		}

		running := summary.State == stateRunning
		if !running {
			// Exited or dead containers owned by us are stale: remove them.
			c.logger.Info("removing stale runner container",
				slog.String("container", shortID(containerID)),
				slog.String("state", string(summary.State))) //nolint:unconvert // SDK string type
			if err := c.removeContainer(ctx, containerID); err != nil {
				// Removal failed: retain the record so the next pass retries
				// instead of silently discarding it.
				c.logger.Error("failed to remove stale container; retaining for retry",
					slog.String("container", shortID(containerID)),
					slog.String("error", c.registry.RedactError(err).Error()))
				_ = c.tracker.Recover(name, containerID, reconcile.PhaseCleaning, time.Time{})
				c.scheduleCleanupRetry(name)
				c.persist(name)
				continue
			}
			c.forget(name)
			c.releaseIdentity(ctx, summary.Labels[docker.LabelRunner])
			continue
		}

		started, err := c.provision.StartedAt(ctx, containerID)
		if err != nil || started.IsZero() {
			// The container's state cannot be established safely. Retain it
			// in the unknown phase; it is never removed automatically.
			c.logger.Warn("cannot determine runner start time; retaining container as unknown",
				slog.String("container", shortID(containerID)),
				slog.String("error", func() string {
					if err != nil {
						return c.registry.RedactError(err).Error()
					}
					return "start time unavailable"
				}()))
			_ = c.tracker.Recover(name, containerID, reconcile.PhaseUnknown, time.Time{})
			c.persist(name)
			continue
		}

		// A discovered running container with no persisted running state is
		// recovered as unknown, never idle: it may be executing a legitimate
		// job whose events were lost across the restart. GitHub delivers job
		// events for runners it believes are active, which resolves the
		// phase.
		phase := reconcile.PhaseUnknown
		if err := c.tracker.Recover(name, containerID, phase, started); err != nil {
			c.logger.Warn("recovery conflict", slog.String("runner", name), slog.String("error", err.Error()))
			continue
		}
		c.persist(name)
		c.logger.Info("recovered runner container",
			slog.String("runner", name),
			slog.String("container", shortID(containerID)),
			slog.String("phase", phase.String()))
	}

	c.markReconciled()
	return c.store.Flush()
}

// phaseFromState maps a persisted phase string to the lifecycle phase.
// Unknown or unrecognised values map to PhaseUnknown.
func phaseFromState(p state.Phase) reconcile.Phase {
	switch p {
	case state.PhaseProvisioning:
		return reconcile.PhaseProvisioning
	case state.PhaseIdle:
		return reconcile.PhaseIdle
	case state.PhaseRunning:
		return reconcile.PhaseRunning
	case state.PhaseCleaning:
		return reconcile.PhaseCleaning
	default:
		return reconcile.PhaseUnknown
	}
}

func (c *Controller) markReconciled() {
	now := time.Now()
	c.mu.Lock()
	c.lastReconcil = now
	c.mu.Unlock()
	c.metrics.SetReconciled(now)
}

// drain performs graceful shutdown work within the shutdown deadline. It
// runs after the event loop has been joined, so nothing else mutates state.
// Runners are never deleted during drain merely because they are classified
// idle: GitHub can assign a job to an idle runner at any moment, and the
// assignment may not be visible locally before the session closes. Deleting
// such a runner would terminate a legitimate job. Running, unknown and
// ambiguous provisioning records are preserved; pending cleanup is retried
// and records whose removal is not confirmed stay persisted so the next
// start resumes them. The scale set is never deleted here. drainCtx carries
// the shared shutdown deadline.
func (c *Controller) drain(drainCtx context.Context) {
	for name, r := range c.tracker.All() {
		switch r.Phase {
		case reconcile.PhaseCleaning:
			c.logger.Info("completing pending cleanup during drain", slog.String("runner", name))
			if !c.attemptRemoval(drainCtx, name) {
				c.logger.Warn("cleanup not confirmed during drain; record retained for the next start",
					slog.String("runner", name))
			}
		case reconcile.PhaseIdle, reconcile.PhaseRunning, reconcile.PhaseUnknown, reconcile.PhaseProvisioning:
			// Preserved: idle runners may acquire a job, running runners are
			// executing one, unknown runners and ambiguous creations cannot
			// be classified safely.
			c.logger.Info("preserving runner during drain",
				slog.String("runner", name),
				slog.String("phase", r.Phase.String()))
		default:
		}
	}
	c.logger.Info("drain complete", slog.Int("runners_remaining", c.tracker.Total()))
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// Backoff computes bounded exponential backoff with jitter.
func Backoff(attempt int) time.Duration {
	const (
		base = 500 * time.Millisecond
		max  = 30 * time.Second
	)
	d := time.Duration(float64(base) * math.Pow(2, math.Min(float64(attempt), 6)))
	if d > max {
		d = max
	}
	jitter := time.Duration(rand.Int63n(int64(d) / 4)) //nolint:gosec // jitter need not be cryptographic
	return d + jitter
}
