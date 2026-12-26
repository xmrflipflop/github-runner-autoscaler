// Package controller orchestrates the autoscaling loop: it consumes scale
// set messages through the official listener, provisions and reaps hardened
// runner containers through the Docker provisioner, tracks lifecycle state
// and reconciles after restarts.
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

// Controller drives one scale set.
type Controller struct {
	cfg *config.Config
	gh  *gh.Client
	jit JITConfigProvider
	// registryLookup confirms runner registration with GitHub. It is set in
	// New when the concrete client supports it (see RunnerRegistry); tests
	// may override it. Nil disables registration confirmation.
	registryLookup RunnerRegistry
	provision      RunnerProvisioner
	tracker        *reconcile.Tracker
	store          *state.Store
	registry       *security.SecretRegistry
	logger         *slog.Logger
	metrics        *telemetry.Metrics
	scaleSetID     int
	session        listener.Client

	mu           sync.Mutex
	lastStats    *scaleset.RunnerScaleSetStatistic
	lastReconcil time.Time
	shutdownCh   chan struct{}
	readyCh      chan struct{} // closed once the controller is fully ready
	readyOnce    sync.Once

	// The event loop is the only goroutine that makes lifecycle decisions
	// or mutates tracker and store state while the controller runs. Scale
	// messages are handed to it through requests; reconciliation ticks run
	// inside it. loopStopped is closed when the loop exits.
	requests          chan loopRequest
	loopStopped       chan struct{}
	reconcileInterval time.Duration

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

	// Readiness signals (guarded by mu): the outcome of the latest Docker
	// operation, the GitHub message session's latest poll, and the event
	// loop's latest iteration.
	dockerOK      bool
	sessionOK     bool
	sessionLastOK time.Time
	loopHeartbeat time.Time

	// provisionFailures and lastProvisionFailure track consecutive
	// provisioning failures for bounded exponential-backoff retries. UUID
	// runner names make per-runner attempt counting impossible, so the
	// budget is instance-wide. The counter resets on the first success.
	provisionFailures    int
	lastProvisionFailure time.Time
}

// loopRequest carries one listener message into the event loop.
type loopRequest struct {
	ctx  context.Context
	msg  *scaleset.RunnerScaleSetMessage
	done chan error
}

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

// New builds a controller from validated components.
func New(cfg *config.Config, ghClient *gh.Client, provisioner RunnerProvisioner, store *state.Store, registry *security.SecretRegistry, logger *slog.Logger, metrics *telemetry.Metrics) *Controller {
	policy := reconcile.CapacityPolicy{
		MaxRunners:     cfg.MaxRunners,
		MinIdleRunners: cfg.MinIdleRunners,
	}
	return &Controller{
		cfg:            cfg,
		gh:             ghClient,
		jit:            ghClient,
		registryLookup: registryLookup(ghClient),
		provision:      provisioner,
		tracker:        reconcile.NewTracker(policy, cfg.RunnerResourceLimitMode),
		store:          store,
		registry:       registry,
		logger:         logger.With("component", "controller"),
		metrics:        metrics,
		shutdownCh:     make(chan struct{}),
		readyCh:        make(chan struct{}),

		requests:          make(chan loopRequest),
		loopStopped:       make(chan struct{}),
		reconcileInterval: defaultReconcileInterval,
		cleanupRetry:      map[string]retryState{},
		statusChecks:      map[string]time.Time{},
		retireChecks:      map[string]time.Time{},
		pendingDeregister: map[string]retryState{},
	}
}

// registryLookup returns the authoritative registration lookup for the
// concrete GitHub client, or nil when it does not provide one. A nil client
// (test wiring) has no lookup.
func registryLookup(client *gh.Client) RunnerRegistry {
	if client == nil {
		return nil
	}
	if r, ok := any(client).(RunnerRegistry); ok {
		return r
	}
	return nil
}

// SetRunnerRegistry overrides the authoritative runner-registration lookup.
// It is used by tests; production wiring happens in New.
func (c *Controller) SetRunnerRegistry(r RunnerRegistry) { c.registryLookup = r }

// SetJITProvider overrides the JIT config provider (used by tests).
func (c *Controller) SetJITProvider(p JITConfigProvider) { c.jit = p }

// ScaleSetID returns the active scale set ID.
func (c *Controller) ScaleSetID() int { return c.scaleSetID }

// LastReconciliation returns the time of the last successful reconcile pass.
func (c *Controller) LastReconciliation() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastReconcil
}

// ReconcileInterval returns the reconciliation tick interval of the event
// loop.
func (c *Controller) ReconcileInterval() time.Duration { return c.reconcileInterval }

// Readiness detail names reported by ReadinessDetails.
const (
	ReadyDocker        = "docker"
	ReadyGitHubSession = "github_session"
	ReadyEventLoop     = "event_loop"
)

// ReadinessDetails reports the independent readiness signals. Callers
// combine them with the startup latch (Ready):
//   - docker: the latest Docker operation (reconciliation ListManaged,
//     runner creation or removal) succeeded. It drops on a failed Docker
//     reconciliation and recovers on the next successful Docker operation,
//     independent of GitHub message handling.
//   - github_session: the latest GitHub message-session poll succeeded and
//     one succeeded within sessionStaleAfter.
//   - event_loop: the single decision loop completed an iteration within
//     three reconcile intervals (it ticks every interval), so it is not
//     wedged.
func (c *Controller) ReadinessDetails() map[string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	return map[string]bool{
		ReadyDocker:        c.dockerOK,
		ReadyGitHubSession: c.sessionOK && !c.sessionLastOK.IsZero() && now.Sub(c.sessionLastOK) <= sessionStaleAfter,
		ReadyEventLoop:     !c.loopHeartbeat.IsZero() && now.Sub(c.loopHeartbeat) <= 3*c.reconcileInterval,
	}
}

func (c *Controller) setDockerOK(ok bool) {
	c.mu.Lock()
	c.dockerOK = ok
	c.mu.Unlock()
}

func (c *Controller) beat() {
	c.mu.Lock()
	c.loopHeartbeat = time.Now()
	c.mu.Unlock()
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
type observedSession struct {
	listener.Client
	ctrl *Controller
}

func (s *observedSession) GetMessage(ctx context.Context, lastMessageID, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error) {
	msg, err := s.Client.GetMessage(ctx, lastMessageID, maxCapacity)
	if err == nil || !errors.Is(err, context.Canceled) {
		s.ctrl.recordSessionPoll(err)
	}
	return msg, err
}

// ShutdownRequested reports whether graceful shutdown has begun.
func (c *Controller) ShutdownRequested() bool {
	select {
	case <-c.shutdownCh:
		return true
	default:
		return false
	}
}

// MarkReady marks the controller ready. It is idempotent and safe to call
// from any goroutine; readiness is only reported after scale set
// registration, image verification and restart recovery all succeed.
func (c *Controller) MarkReady() {
	c.readyOnce.Do(func() { close(c.readyCh) })
}

// Ready reports whether the controller has completed its startup sequence.
func (c *Controller) Ready() bool {
	select {
	case <-c.readyCh:
		return true
	default:
		return false
	}
}

// Run executes the startup sequence: ensure scale set, recover state, then
// serve listener messages until ctx is canceled. It returns after draining
// within the configured shutdown timeout.
func (c *Controller) Run(ctx context.Context) error {
	scaleSet, err := c.gh.EnsureScaleSet(ctx, c.cfg)
	if err != nil {
		return fmt.Errorf("scale set registration failed: %w", err)
	}
	c.scaleSetID = scaleSet.ID
	c.gh.SetScaleSetID(scaleSet.ID)
	c.logger.Info("scale set ready",
		slog.Int("scale_set_id", scaleSet.ID),
		slog.String("name", scaleSet.Name),
	)

	// Record the full ownership identity so runner containers carry the
	// scale set and deletion validates it (see provisioner.ownsContainer).
	if sp, ok := c.provision.(interface {
		SetScaleSetIdentity(id int, name string)
	}); ok {
		sp.SetScaleSetIdentity(scaleSet.ID, scaleSet.Name)
	}

	if err := c.provision.EnsureImage(ctx); err != nil {
		return err
	}

	if err := c.recover(ctx); err != nil {
		return fmt.Errorf("restart reconciliation failed: %w", err)
	}

	owner := c.cfg.ControllerInst
	session, err := c.gh.MessageSession(ctx, scaleSet.ID, owner)
	if err != nil {
		return err
	}
	c.session = session
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := session.Close(closeCtx); err != nil && !errors.Is(err, context.Canceled) {
			c.logger.Warn("failed to close message session", slog.String("error", c.registry.RedactError(err).Error()))
		}
	}()

	c.recordSessionPoll(nil) // a newly established session is healthy
	l, err := listener.New(&observedSession{Client: session, ctrl: c}, listener.Config{
		ScaleSetID: scaleSet.ID,
		MaxRunners: c.cfg.MaxRunners,
		Logger:     c.logger.With("component", "listener"),
	})
	if err != nil {
		return fmt.Errorf("failed to create listener: %w", err)
	}

	// The controller is fully ready only after scale set registration, image
	// verification, restart recovery and message session establishment.
	c.MarkReady()

	return c.serve(ctx, l)
}

// messageListener is the part of listener.Listener the controller drives.
type messageListener interface {
	Run(ctx context.Context, scaler listener.Scaler) error
}

// serve runs the event loop and the listener until the listener returns,
// then shuts down. The event loop is joined BEFORE shutdown begins, so no
// reconciliation pass can mutate state concurrently with drain or the final
// state write.
func (c *Controller) serve(ctx context.Context, l messageListener) error {
	loopCtx, stopLoop := context.WithCancel(ctx)
	defer stopLoop()
	go c.eventLoop(loopCtx)

	runErr := l.Run(ctx, &scaler{ctrl: c})
	if errors.Is(runErr, context.Canceled) {
		runErr = nil
	}

	stopLoop()
	<-c.loopStopped

	// Graceful shutdown: stop provisioning, preserve running jobs, retry
	// pending cleanup, persist state. Never delete the scale set.
	c.beginShutdown()
	c.drain(ctx)
	if err := c.store.Flush(); err != nil {
		c.logger.Error("failed to persist final state", "error", c.registry.RedactError(err).Error())
	}

	return runErr
}

// eventLoop is the controller's single decision-making goroutine. Listener
// messages and periodic reconciliation are processed strictly one at a time,
// which orders provisioning, adoption, cleanup and capacity decisions and
// leaves no window for two passes to act on the same runner.
func (c *Controller) eventLoop(ctx context.Context) {
	defer close(c.loopStopped)
	ticker := time.NewTicker(c.reconcileInterval)
	defer ticker.Stop()
	c.beat()
	for {
		select {
		case <-ctx.Done():
			return
		case req := <-c.requests:
			req.done <- c.handleMessage(req.ctx, req.msg)
		case <-ticker.C:
			c.tick(ctx)
		}
		c.beat()
	}
}

// tick performs one continuous reconciliation pass, independent of GitHub
// job messages:
//   - Docker state: exited/crashed/vanished runners, ambiguous creations and
//     untracked managed containers (reconcileDocker);
//   - pending cleanup: every cleaning record is retried on a bounded
//     per-runner schedule, including containers that are still running;
//   - timers: idle timeout, maximum lifetime, failed-record retention;
//   - desired capacity from the last authoritative statistics, so failed
//     provisioning is retried without waiting for a new GitHub message.
func (c *Controller) tick(ctx context.Context) {
	if c.ShutdownRequested() {
		return
	}
	if err := c.reconcileDocker(ctx); err != nil {
		c.metrics.IncReconcileFailure()
		c.logger.Warn("periodic reconciliation failed",
			"error", c.registry.RedactError(err).Error())
	} else {
		c.markReconciled()
	}
	c.retryCleanup(ctx)
	c.reapExpired(ctx)
	c.retryDeregistrations(ctx)

	stats := c.statistics()
	if stats != nil {
		if err := c.scaleTo(ctx, stats.TotalAssignedJobs); err != nil {
			c.logger.Warn("periodic capacity reconciliation failed",
				"error", c.registry.RedactError(err).Error())
		}
	}
	c.updateGauges(stats)
	if err := c.store.Flush(); err != nil {
		c.logger.Warn("failed to persist state after reconciliation",
			"error", c.registry.RedactError(err).Error())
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
func (c *Controller) reconcileDocker(ctx context.Context) error {
	managed, err := c.provision.ListManaged(ctx)
	if err != nil {
		c.setDockerOK(false)
		return err
	}
	c.setDockerOK(true)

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
			if err := c.provision.Remove(ctx, summary.ID); err != nil {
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
			c.logger.Info("reconciliation: ambiguous creation confirmed absent; releasing capacity",
				slog.String("runner", r.Name))
			if err := c.tracker.Move(r.Name, reconcile.PhaseFailed); err == nil {
				c.persist(r.Name)
			}
			// The JIT configuration created an (offline) identity before
			// the creation attempt; no container runs it.
			c.releaseIdentity(ctx, r.Name)
		}
		return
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

// scaler adapts Controller to listener.Scaler.
type scaler struct {
	ctrl *Controller
}

func (s *scaler) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	return s.ctrl.Scale(ctx, msg)
}

// errLoopStopped is returned by Scale after the event loop has exited.
var errLoopStopped = errors.New("controller event loop stopped")

// Scale hands one poll result to the event loop and waits for it to be
// processed. It must only be called while serve is running.
func (c *Controller) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	req := loopRequest{ctx: ctx, msg: msg, done: make(chan error, 1)}
	select {
	case c.requests <- req:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.loopStopped:
		return errLoopStopped
	}
	return <-req.done
}

// handleMessage processes one poll result inside the event loop. It must be
// idempotent: the listener redelivers a message when handling returns an
// error. Returning an error stops the listener (and the controller), so
// recoverable Docker failures are retried by reconciliation instead.
func (c *Controller) handleMessage(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	if c.ShutdownRequested() {
		// Stop acquiring new work; redelivered messages will be requeued by
		// GitHub after the session closes.
		return nil
	}

	c.mu.Lock()
	if msg != nil && msg.Statistics != nil {
		c.lastStats = msg.Statistics
	}
	stats := c.lastStats
	c.mu.Unlock()

	if msg == nil {
		// Long poll timeout with no activity: nothing to do beyond timers.
		// Reconciliation ticks keep converging on the last statistics.
		c.reapExpired(ctx)
		return c.store.Flush()
	}

	// Acquire jobs first so they are assigned as early as possible. If a
	// later step fails, the message is redelivered and AcquireJobs runs
	// again, which is safe: acquiring an already acquired job is a no-op.
	if len(msg.JobAvailableMessages) > 0 {
		requestIDs := make([]int64, 0, len(msg.JobAvailableMessages))
		for _, job := range msg.JobAvailableMessages {
			requestIDs = append(requestIDs, job.RunnerRequestID)
		}
		if _, err := c.sessionAcquire(ctx, requestIDs); err != nil {
			return fmt.Errorf("failed to acquire jobs: %w", err)
		}
	}

	for _, started := range msg.JobStartedMessages {
		c.handleJobStarted(started)
	}
	for _, completed := range msg.JobCompletedMessages {
		c.handleJobCompleted(ctx, completed)
	}

	if stats != nil {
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
	c.updateGauges(stats)
	return c.store.Flush()
}

// statistics returns the last authoritative statistics.
func (c *Controller) statistics() *scaleset.RunnerScaleSetStatistic {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastStats
}

func (c *Controller) updateGauges(stats *scaleset.RunnerScaleSetStatistic) {
	if c.metrics == nil {
		return
	}
	counts := c.tracker.CountByPhase()
	c.metrics.SetGauges(
		c.policyDesired(lastAssigned(stats)),
		counts[reconcile.PhaseIdle],
		counts[reconcile.PhaseRunning],
		counts[reconcile.PhaseProvisioning],
	)
}

// lastAssigned returns the authoritative assigned-job count from the latest
// statistics. TotalAssignedJobs already includes running jobs; see
// scaleTo for the rationale.
func lastAssigned(stats *scaleset.RunnerScaleSetStatistic) int {
	if stats == nil {
		return 0
	}
	return stats.TotalAssignedJobs
}

func (c *Controller) sessionAcquire(ctx context.Context, requestIDs []int64) ([]int64, error) {
	if c.session == nil {
		return nil, errors.New("message session not established")
	}
	return c.session.AcquireJobs(ctx, requestIDs)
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

	st, err := c.registryLookup.RunnerStatus(ctx, name)
	if err != nil {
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

// scaleTo converges runner capacity toward the desired count derived from
// authoritative GitHub statistics. MAX_RUNNERS bounds the physical runner
// count (tracker.Physical), which includes ambiguous creations and unknown
// or cleaning records that still hold a container. Scale-down is active:
// surplus idle runners are retired immediately while running jobs are always
// preserved.
//
// A newly provisioned container is tracked as provisioning (not idle):
// container startup is not proof of GitHub registration. The runner becomes
// idle only when an authoritative registration lookup (or a job event)
// confirms it; the registration-timeout reaper removes runners that never
// confirm.
func (c *Controller) scaleTo(ctx context.Context, assignedJobs int) error {
	desired := c.policyDesired(assignedJobs)
	c.logger.Info("capacity check",
		slog.Int("assigned_jobs", assignedJobs),
		slog.Int("desired", desired),
		slog.Int("physical", c.tracker.Physical()),
		slog.Int("in_flight", c.tracker.InFlight()),
	)

	// Active scale-down: retire surplus idle runners now instead of waiting
	// for the idle timeout. Running runners are never retired here, and an
	// idle runner is retired only after GitHub confirms it is not busy and it
	// was withdrawn from scheduling (retireIdle).
	for _, name := range c.tracker.SurplusIdle(desired) {
		if c.ShutdownRequested() {
			break
		}
		c.retireIdle(ctx, name, "surplus capacity")
	}

	gap := c.tracker.ScaleUpGap(assignedJobs)
	if limit := c.cfg.MaxConcurrentP - c.tracker.InFlight(); gap > limit {
		gap = limit
	}
	if gap <= 0 {
		return c.store.Flush()
	}

	// Bounded retries with exponential backoff: after consecutive
	// provisioning failures the controller waits with growing delay before
	// retrying, so a persistently failing provisioning path cannot be
	// hammered forever. The first success resets the budget.
	c.mu.Lock()
	failures := c.provisionFailures
	backoff := Backoff(failures)
	inBackoff := failures > 0 && time.Since(c.lastProvisionFailure) < backoff
	c.mu.Unlock()
	if inBackoff {
		c.logger.Warn("provisioning backing off after consecutive failures",
			slog.Int("consecutive_failures", failures),
			slog.String("retry_in", backoff.String()))
		return c.store.Flush()
	}

	for range gap {
		if c.ShutdownRequested() {
			return nil
		}
		name := c.tracker.NextRunnerName("runner")
		if err := c.tracker.Add(&reconcile.Runner{
			Name:      name,
			Phase:     reconcile.PhaseProvisioning,
			CreatedAt: time.Now(),
		}); err != nil {
			return err
		}
		c.persist(name)
		// The provisioning intent must be on disk before GitHub creates an
		// identity or Docker a container for it: after a crash in between,
		// recover() finds the record and releases what it left behind.
		// Without a durable intent provisioning stops (fail closed).
		if err := c.store.Flush(); err != nil {
			c.forget(name)
			return fmt.Errorf("failed to persist provisioning intent: %w", err)
		}

		provisionStart := time.Now()
		jit, err := c.jit.GenerateJITConfig(ctx, c.scaleSetID, name)
		if err != nil {
			// No container can exist without a JIT configuration.
			c.failProvisioning(ctx, name, "", false, err)
			break
		}
		containerID, err := c.provision.CreateRunner(ctx, name, jit, "")
		if err != nil {
			c.failProvisioning(ctx, name, containerID, true, err)
			break
		}
		c.provisionSucceeded()
		c.setDockerOK(true)
		c.metrics.AddProvisionLatency(time.Since(provisionStart).Seconds())
		_ = c.tracker.SetContainer(name, containerID, time.Now())
		// Container startup is not proof of GitHub registration. The runner
		// stays in provisioning (still holding capacity) until an
		// authoritative registration lookup or a job event confirms it;
		// reconcileDocker/observeRunner drives that transition and
		// reapExpired reaps runners that never confirm within
		// RUNNER_REGISTRATION_TIMEOUT.
		c.persist(name)
		// Check GitHub right away (a new runner is normally still offline,
		// which starts its not-ready window); later reconciliation ticks
		// confirm readiness once GitHub reports it online. It holds
		// capacity until then.
		c.observeRunner(ctx, name)
	}
	return c.store.Flush()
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
			slog.String("runner", name))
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
		MaxRunners:     c.cfg.MaxRunners,
		MinIdleRunners: c.cfg.MinIdleRunners,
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
	for _, name := range c.tracker.ExpireIdle(c.cfg.RunnerIdleTimeout, now) {
		c.retireIdle(ctx, name, "idle timeout")
	}
	for _, name := range c.tracker.ExpireLifetime(c.cfg.RunnerMaxLifetime, now) {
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
		for _, name := range c.tracker.NotReadyExpired(c.cfg.RunnerRegistrationTimeout, now) {
			c.retireNotReady(ctx, name)
		}
	} else {
		// No authoritative status source: reap unconfirmed provisioning
		// runners by age alone. Unknown runners are never reaped here.
		for _, name := range c.tracker.RegistrationTimeoutExceeded(c.cfg.RunnerRegistrationTimeout, now) {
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
		if err := c.provision.Remove(ctx, r.ContainerID); err != nil {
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
	if !c.retireAttemptDue(name) {
		return false
	}
	now := time.Now()
	st, err := c.registryLookup.RunnerStatus(ctx, name)
	if err != nil {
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
	if !slices.Contains(c.tracker.NotReadyExpired(c.cfg.RunnerRegistrationTimeout, now), name) {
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
	if !ok {
		return false
	}
	_, err := c.registryLookup.DeregisterRunner(ctx, name, c.scaleSetID)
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
func (c *Controller) releaseIdentity(ctx context.Context, name string) {
	if name == "" || c.registryLookup == nil || c.scaleSetID == 0 {
		return
	}
	if _, pending := c.pendingDeregister[name]; !pending {
		c.pendingDeregister[name] = retryState{}
	}
	c.store.AddPendingDeregistration(name)
	c.flushIntent(name, "identity deregistration")
	c.deregister(ctx, name)
}

// deregister removes the GitHub identity of a runner whose container is
// confirmed gone. Absent identities and identities owned by another scale
// set end the attempt; transient failures are retried on a bounded schedule.
func (c *Controller) deregister(ctx context.Context, name string) {
	removed, err := c.registryLookup.DeregisterRunner(ctx, name, c.scaleSetID)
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
// announces. Cleanup proceeds when the write fails: it only removes
// resources, and the record last written to disk still references the
// runner, so recover() resumes the cleanup after a crash.
func (c *Controller) flushIntent(name, intent string) {
	if err := c.store.Flush(); err != nil {
		c.logger.Warn("failed to persist intent before acting; proceeding",
			slog.String("runner", name),
			slog.String("intent", intent),
			slog.String("error", c.registry.RedactError(err).Error()))
	}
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
func (c *Controller) recover(ctx context.Context) error {
	managed, err := c.provision.ListManaged(ctx)
	if err != nil {
		c.setDockerOK(false)
		return err
	}
	c.setDockerOK(true)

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
			if err := c.provision.Remove(ctx, rec.ContainerID); err != nil {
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
			if err := c.provision.Remove(ctx, containerID); err != nil {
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
	c.mu.Lock()
	c.lastReconcil = time.Now()
	c.mu.Unlock()
}

// beginShutdown stops new provisioning.
func (c *Controller) beginShutdown() {
	select {
	case <-c.shutdownCh:
	default:
		close(c.shutdownCh)
	}
}

// drain performs graceful shutdown work within the shutdown deadline. It
// runs after the event loop has been joined, so nothing else mutates state.
// Runners are never deleted during drain merely because they are classified
// idle: GitHub can assign a job to an idle runner at any moment, and the
// assignment may not be visible locally before the session closes. Deleting
// such a runner would terminate a legitimate job. Running, unknown and
// ambiguous provisioning records are preserved; pending cleanup is retried
// and records whose removal is not confirmed stay persisted so the next
// start resumes them. The scale set is never deleted here.
func (c *Controller) drain(ctx context.Context) {
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.cfg.ShutdownTimeout)
	defer cancel()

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
