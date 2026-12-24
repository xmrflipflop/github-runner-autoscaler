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

// stateRunning is the Docker container state reported for running runners.
const stateRunning = "running"

// Controller drives one scale set.
type Controller struct {
	cfg        *config.Config
	gh         *gh.Client
	jit        JITConfigProvider
	provision  RunnerProvisioner
	tracker    *reconcile.Tracker
	store      *state.Store
	registry   *security.SecretRegistry
	logger     *slog.Logger
	metrics    *telemetry.Metrics
	scaleSetID int
	session    listener.Client

	mu           sync.Mutex
	lastStats    *scaleset.RunnerScaleSetStatistic
	lastReconcil time.Time
	shutdownCh   chan struct{}
	readyCh      chan struct{} // closed once the controller is fully ready
	readyOnce    sync.Once
	reconcileMu  sync.Mutex // serialises Docker reconciliation passes

	// provisionFailures and lastProvisionFailure track consecutive
	// provisioning failures for bounded exponential-backoff retries. UUID
	// runner names make per-runner attempt counting impossible, so the
	// budget is instance-wide. The counter resets on the first success.
	provisionFailures    int
	lastProvisionFailure time.Time
}

// failedRecordRetention is how long failed runner records are kept for
// observability before being garbage-collected.
const failedRecordRetention = 10 * time.Minute

// New builds a controller from validated components.
func New(cfg *config.Config, ghClient *gh.Client, provisioner RunnerProvisioner, store *state.Store, registry *security.SecretRegistry, logger *slog.Logger, metrics *telemetry.Metrics) *Controller {
	policy := reconcile.CapacityPolicy{
		MaxRunners:     cfg.MaxRunners,
		MinIdleRunners: cfg.MinIdleRunners,
	}
	return &Controller{
		cfg:        cfg,
		gh:         ghClient,
		jit:        ghClient,
		provision:  provisioner,
		tracker:    reconcile.NewTracker(policy, cfg.RunnerResourceLimitMode),
		store:      store,
		registry:   registry,
		logger:     logger.With("component", "controller"),
		metrics:    metrics,
		shutdownCh: make(chan struct{}),
		readyCh:    make(chan struct{}),
	}
}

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
// run the listener until ctx is canceled. It returns after draining within
// the configured shutdown timeout.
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

	l, err := listener.New(session, listener.Config{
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

	// Continuous Docker reconciliation independent of GitHub job messages:
	// detects exited/crashed runners and untracked containers even when the
	// scale set is idle.
	reconcileCtx, stopReconcile := context.WithCancel(ctx)
	defer stopReconcile()
	go c.reconcileLoop(reconcileCtx)

	scaler := &scaler{ctrl: c}

	runErr := l.Run(ctx, scaler)
	if errors.Is(runErr, context.Canceled) {
		runErr = nil
	}

	// Graceful shutdown: stop provisioning, preserve running jobs, remove
	// idle runners, persist state. Never delete the scale set.
	c.beginShutdown()
	c.drain(ctx)
	if err := c.store.Flush(); err != nil {
		c.logger.Error("failed to persist final state", "error", c.registry.RedactError(err).Error())
	}

	return runErr
}

// reconcileLoop runs periodic Docker reconciliation independent of GitHub
// job messages. Runners that crash, exit early or are killed by a daemon
// restart are detected here even when no job events arrive.
func (c *Controller) reconcileLoop(ctx context.Context) {
	const interval = 30 * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if c.ShutdownRequested() {
				return
			}
			c.reconcileMu.Lock()
			err := c.reconcileDocker(ctx)
			c.reconcileMu.Unlock()
			if err != nil {
				c.metrics.IncReconcileFailure()
				c.logger.Warn("periodic reconciliation failed",
					"error", c.registry.RedactError(err).Error())
				continue
			}
			c.markReconciled()
		}
	}
}

// reconcileDocker performs one continuous reconciliation pass against the
// Docker daemon, independent of GitHub job messages:
//   - tracked runners whose containers exited are cleaned up and their
//     capacity released;
//   - tracked runners whose containers vanished are dropped;
//   - managed containers discovered without a tracker record are adopted
//     (running ones as unknown, exited ones removed);
//   - runners in the unknown phase whose containers have exited are removed
//     only once their exit is confirmed.
func (c *Controller) reconcileDocker(ctx context.Context) error {
	managed, err := c.provision.ListManaged(ctx)
	if err != nil {
		return err
	}

	byID := make(map[string]container.Summary, len(managed))
	for _, summary := range managed {
		byID[summary.ID] = summary
	}

	// Reconcile tracked runners against actual container state.
	for name, r := range c.tracker.All() {
		summary, found := byID[r.ContainerID]
		if !found && r.ContainerID != "" {
			// Container is gone: release the record.
			c.logger.Info("reconciliation: tracked runner container vanished; releasing record",
				slog.String("runner", name))
			c.tracker.Remove(name)
			c.store.Delete(name)
			continue
		}
		if !found {
			continue // no container ID recorded yet (provisioning in progress)
		}

		running := summary.State == stateRunning
		if running {
			// Still alive. Resolve unknown runners whose state is now
			// established: a running container with a known start time and no
			// job events is treated as idle only if it has not exceeded the
			// idle timeout; otherwise it stays unknown.
			if r.Phase == reconcile.PhaseUnknown {
				started, err := c.provision.StartedAt(ctx, r.ContainerID)
				if err == nil && !started.IsZero() && time.Since(started) <= c.cfg.RunnerIdleTimeout {
					if mvErr := c.tracker.Move(name, reconcile.PhaseIdle); mvErr == nil {
						r2, _ := c.tracker.Get(name)
						if r2 != nil {
							r2.StartedAt = started
						}
						c.logger.Info("reconciliation: unknown runner resolved to idle",
							slog.String("runner", name))
					}
				}
			}
			continue
		}

		// Container exited but the tracker still believes it is running or
		// idle. A runner tracked as running may be executing a legitimate job
		// whose completion event has not been delivered yet: removing it here
		// would terminate that job. The job completion path (which retries on
		// redelivery) is the authoritative remover for running runners.
		// Only runners not tracked as running are safe to reclaim here.
		if r.Phase == reconcile.PhaseRunning {
			c.logger.Warn("reconciliation: running runner container exited; deferring removal until job completion is delivered",
				slog.String("runner", name))
			continue
		}

		// Container exited. Clean it up and release capacity. This covers
		// runners that crashed, ran out of memory or were killed by a daemon
		// restart without any GitHub job event.
		c.logger.Info("reconciliation: runner container exited; removing",
			slog.String("runner", name),
			slog.String("state", string(summary.State))) //nolint:unconvert // SDK string type
		if err := c.tracker.Move(name, reconcile.PhaseCleaning); err != nil {
			c.logger.Warn("reconciliation: lifecycle transition rejected",
				slog.String("runner", name),
				slog.String("error", err.Error()))
			continue
		}
		if err := c.provision.Remove(ctx, r.ContainerID); err != nil {
			c.logger.Error("reconciliation: failed to remove exited runner; will retry",
				slog.String("runner", name),
				slog.String("error", c.registry.RedactError(err).Error()))
			continue
		}
		c.tracker.Remove(name)
		c.store.Delete(name)
	}

	// Adopt managed containers not covered by any tracker record.
	for _, summary := range managed {
		name := summary.Labels[docker.LabelRunner]
		if name == "" {
			name = fmt.Sprintf("recovered-%s", shortID(summary.ID))
		}
		if _, tracked := c.tracker.Get(name); tracked {
			continue
		}
		if summary.State != "running" {
			c.logger.Info("reconciliation: removing untracked stale container",
				slog.String("container", shortID(summary.ID)))
			if err := c.provision.Remove(ctx, summary.ID); err != nil {
				c.logger.Error("reconciliation: failed to remove stale container; retaining",
					slog.String("container", shortID(summary.ID)),
					slog.String("error", c.registry.RedactError(err).Error()))
				_ = c.tracker.Recover(name, summary.ID, reconcile.PhaseCleaning, time.Time{})
				continue
			}
			c.tracker.Remove(name)
			c.store.Delete(name)
			continue
		}
		started, err := c.provision.StartedAt(ctx, summary.ID)
		if err != nil || started.IsZero() {
			c.logger.Warn("reconciliation: untracked running container state undetermined; retaining as unknown",
				slog.String("container", shortID(summary.ID)))
			_ = c.tracker.Recover(name, summary.ID, reconcile.PhaseUnknown, time.Time{})
			continue
		}
		c.logger.Info("reconciliation: adopting untracked running container as unknown",
			slog.String("runner", name),
			slog.String("container", shortID(summary.ID)))
		_ = c.tracker.Recover(name, summary.ID, reconcile.PhaseUnknown, started)
	}

	if err := c.store.Flush(); err != nil {
		return err
	}
	return nil
}

// scaler adapts Controller to listener.Scaler.
type scaler struct {
	ctrl *Controller
}

func (s *scaler) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	return s.ctrl.Scale(ctx, msg)
}

// Scale handles one poll result. It must be idempotent: the listener
// redelivers messages when Scale returns an error.
func (c *Controller) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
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
		// Long poll timeout with no activity: nothing to do. The tracker
		// still enforces idle/lifetime cleanup on the next reconcile tick.
		c.reapExpired(ctx, stats)
		return nil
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
		if err := c.handleJobStarted(ctx, started); err != nil {
			return err
		}
	}
	for _, completed := range msg.JobCompletedMessages {
		if err := c.handleJobCompleted(ctx, completed); err != nil {
			return err
		}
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

	c.reapExpired(ctx, stats)
	c.markReconciled()
	if c.metrics != nil {
		counts := c.tracker.CountByPhase()
		c.metrics.SetGauges(
			c.policyDesired(lastAssigned(stats)),
			counts[reconcile.PhaseIdle],
			counts[reconcile.PhaseRunning],
			counts[reconcile.PhaseProvisioning],
		)
	}
	return nil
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

func (c *Controller) handleJobStarted(ctx context.Context, job *scaleset.JobStarted) error {
	c.logger.Info("job started",
		slog.String("job_id", job.JobID),
		slog.String("runner", job.RunnerName),
	)
	r, ok := c.tracker.Get(job.RunnerName)
	if !ok {
		c.logger.Info("job started on untracked runner; skipping", slog.String("runner", job.RunnerName))
		return nil
	}
	// A job started on an unknown runner resolves its phase: GitHub confirms
	// the runner is real and executing a job, so it is safe to track as
	// running.
	if err := c.tracker.Move(job.RunnerName, reconcile.PhaseRunning); err != nil {
		// Duplicate or out-of-order message: log and continue.
		c.logger.Warn("lifecycle transition rejected",
			slog.String("runner", job.RunnerName),
			slog.String("error", err.Error()))
		return nil
	}
	r.JobID = job.JobID
	c.store.Upsert(state.RunnerRecord{
		Name:        r.Name,
		ContainerID: r.ContainerID,
		JobID:       r.JobID,
		Phase:       state.Phase(r.Phase.String()),
		StartedAt:   r.StartedAt.UTC().Format(time.RFC3339),
	})
	return nil
}

func (c *Controller) handleJobCompleted(ctx context.Context, job *scaleset.JobCompleted) error {
	c.logger.Info("job completed",
		slog.String("job_id", job.JobID),
		slog.String("runner", job.RunnerName),
		slog.String("result", job.Result),
	)
	r, ok := c.tracker.Get(job.RunnerName)
	if !ok {
		c.logger.Info("job completed on untracked runner; nothing to remove", slog.String("runner", job.RunnerName))
		return nil
	}
	// Cleanup is idempotent and retried: a runner already in the cleaning
	// phase (for example after a redelivered completion message) resumes
	// removal instead of rejecting the operation. This prevents abandoned
	// containers and permanently consumed capacity when Docker removal
	// fails transiently.
	if r.Phase != reconcile.PhaseCleaning {
		if err := c.tracker.Move(job.RunnerName, reconcile.PhaseCleaning); err != nil {
			c.logger.Warn("lifecycle transition rejected",
				slog.String("runner", job.RunnerName),
				slog.String("error", err.Error()))
			return nil
		}
		c.store.Upsert(state.RunnerRecord{
			Name:        r.Name,
			ContainerID: r.ContainerID,
			JobID:       r.JobID,
			Phase:       state.PhaseCleaning,
			StartedAt:   r.StartedAt.UTC().Format(time.RFC3339),
		})
	}
	if err := c.provision.Remove(ctx, r.ContainerID); err != nil {
		// Removal failed: the record stays in the cleaning phase so the
		// redelivered message retries until removal succeeds.
		return fmt.Errorf("failed to remove runner container for %q: %w", job.RunnerName, err)
	}
	c.tracker.Remove(job.RunnerName)
	c.store.Delete(job.RunnerName)
	if c.metrics != nil {
		c.metrics.IncCompletedJob()
	}
	return nil
}

// scaleTo converges runner capacity toward the desired count derived from
// authoritative GitHub statistics. Failed and unknown records hold no
// capacity; capacity accounting uses tracker.Active(). Scale-down is
// active: surplus idle runners are retired immediately while running jobs
// are always preserved.
func (c *Controller) scaleTo(ctx context.Context, assignedJobs int) error {
	desired := c.policyDesired(assignedJobs)
	current := c.tracker.Active()
	c.logger.Info("capacity check",
		slog.Int("assigned_jobs", assignedJobs),
		slog.Int("desired", desired),
		slog.Int("current", current),
		slog.Int("in_flight", c.tracker.InFlight()),
	)

	// Active scale-down: retire surplus idle runners now instead of waiting
	// for the idle timeout. Running runners are never retired here.
	for _, name := range c.tracker.SurplusIdle(desired) {
		if c.ShutdownRequested() {
			break
		}
		c.logger.Info("retiring surplus idle runner to converge to desired capacity",
			slog.String("runner", name))
		c.removeRunner(ctx, name)
	}

	gap := desired - c.tracker.Active() - c.tracker.InFlight()
	if gap <= 0 {
		return c.store.Flush()
	}
	if gap > c.cfg.MaxConcurrentP {
		gap = c.cfg.MaxConcurrentP
	}

	// Bounded retries with exponential backoff: after consecutive
	// provisioning failures the controller waits with growing delay before
	// retrying, so a persistently failing provisioning path cannot be
	// hammered forever. The first success resets the budget.
	c.mu.Lock()
	backoff := Backoff(c.provisionFailures)
	inBackoff := c.provisionFailures > 0 && time.Since(c.lastProvisionFailure) < backoff
	c.mu.Unlock()
	if inBackoff {
		c.logger.Warn("provisioning backing off after consecutive failures",
			slog.Int("consecutive_failures", c.provisionFailures),
			slog.String("retry_in", backoff.String()))
		return c.store.Flush()
	}

	for range gap {
		if c.ShutdownRequested() {
			return nil
		}
		name := c.tracker.NextRunnerName("runner")
		r := &reconcile.Runner{
			Name:      name,
			Phase:     reconcile.PhaseProvisioning,
			CreatedAt: time.Now(),
		}
		if err := c.tracker.Add(r); err != nil {
			return err
		}
		c.store.Upsert(state.RunnerRecord{Name: name, Phase: state.PhaseProvisioning})

		provisionStart := time.Now()
		jit, err := c.jit.GenerateJITConfig(ctx, c.scaleSetID, name)
		if err != nil {
			c.failProvisioning(name, err)
			continue
		}
		containerID, err := c.provision.CreateRunner(ctx, name, jit, "")
		if err != nil {
			c.failProvisioning(name, err)
			continue
		}
		c.provisionSucceeded()
		c.metrics.AddProvisionLatency(time.Since(provisionStart).Seconds())
		r.ContainerID = containerID
		r.StartedAt = time.Now()
		if err := c.tracker.Move(name, reconcile.PhaseIdle); err != nil {
			c.logger.Warn("lifecycle transition rejected", slog.String("runner", name), slog.String("error", err.Error()))
		}
		c.store.Upsert(state.RunnerRecord{
			Name:        name,
			ContainerID: containerID,
			Phase:       state.PhaseIdle,
			StartedAt:   r.StartedAt.UTC().Format(time.RFC3339),
		})
	}
	return c.store.Flush()
}

// failProvisioning records a provisioning failure without consuming runner
// capacity. The record moves to the failed phase and is garbage-collected
// after the retention window; the next scale pass can provision a replacement
// because failed records are excluded from capacity accounting. Consecutive
// failures drive the bounded exponential-backoff retry budget.
func (c *Controller) failProvisioning(name string, err error) {
	if mvErr := c.tracker.Move(name, reconcile.PhaseFailed); mvErr != nil {
		c.logger.Warn("failed to mark runner failed",
			slog.String("runner", name),
			slog.String("error", mvErr.Error()))
	}
	c.mu.Lock()
	c.provisionFailures++
	c.lastProvisionFailure = time.Now()
	c.mu.Unlock()
	c.logger.Error("runner provisioning failed",
		slog.String("runner", name),
		slog.Int("consecutive_failures", c.provisionFailures),
		slog.String("error", c.registry.RedactError(err).Error()))
	c.metrics.IncFailedStart()
	c.store.Delete(name)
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
// the maximum lifetime, releasing capacity. Runners whose phase is unknown
// are never removed by timers: their state must be confirmed first.
func (c *Controller) reapExpired(ctx context.Context, stats *scaleset.RunnerScaleSetStatistic) {
	now := time.Now()
	for _, name := range c.tracker.ExpireIdle(c.cfg.RunnerIdleTimeout, now) {
		r, ok := c.tracker.Get(name)
		if !ok || r.Phase != reconcile.PhaseIdle {
			continue
		}
		c.logger.Info("removing idle runner past idle timeout", slog.String("runner", name))
		c.removeRunner(ctx, name)
	}
	for _, name := range c.tracker.ExpireLifetime(c.cfg.RunnerMaxLifetime, now) {
		r, ok := c.tracker.Get(name)
		if !ok {
			continue
		}
		c.logger.Info("removing runner past maximum lifetime",
			slog.String("runner", name),
			slog.String("phase", r.Phase.String()))
		if r.Phase == reconcile.PhaseRunning {
			// Do not kill healthy running jobs on a lifetime timer; log for
			// operators and skip. The job completion path removes it.
			c.logger.Warn("runner exceeded max lifetime while running; deferring removal until job completes",
				slog.String("runner", name))
			continue
		}
		if r.Phase == reconcile.PhaseUnknown {
			// Unknown runners are never removed on timers alone.
			continue
		}
		c.removeRunner(ctx, name)
	}
	for _, name := range c.tracker.RegistrationTimeoutExceeded(c.cfg.RunnerRegistrationTimeout, now) {
		if _, ok := c.tracker.Get(name); !ok {
			continue
		}
		c.logger.Warn("runner exceeded registration timeout; removing", slog.String("runner", name))
		c.removeRunner(ctx, name)
	}
	// Garbage-collect failed records past the retention window so the
	// tracker cannot grow without bound. Their containers were confirmed
	// removed before entering the failed phase.
	for _, name := range c.tracker.ExpireFailed(failedRecordRetention, now) {
		c.tracker.Remove(name)
		c.store.Delete(name)
	}
	_ = stats
}

// removeRunner removes a managed runner container and releases its capacity.
// Removal failures leave the record in the cleaning phase so the next
// reconcile pass retries; the operation is idempotent.
func (c *Controller) removeRunner(ctx context.Context, name string) {
	r, ok := c.tracker.Get(name)
	if !ok {
		return
	}
	if r.Phase != reconcile.PhaseCleaning {
		if err := c.tracker.Move(name, reconcile.PhaseCleaning); err != nil {
			c.logger.Warn("lifecycle transition rejected", slog.String("runner", name), slog.String("error", err.Error()))
			return
		}
	}
	if r.ContainerID != "" {
		if err := c.provision.Remove(ctx, r.ContainerID); err != nil {
			c.logger.Error("failed to remove runner container; will retry",
				slog.String("runner", name),
				slog.String("error", c.registry.RedactError(err).Error()))
			return
		}
	}
	c.tracker.Remove(name)
	c.store.Delete(name)
	if err := c.store.Flush(); err != nil {
		c.logger.Warn("failed to persist state after runner removal",
			slog.String("error", c.registry.RedactError(err).Error()))
	}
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
		return err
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
			// The container is gone: drop the stale record.
			c.logger.Info("dropping stale state record; container no longer exists",
				slog.String("runner", rec.Name))
			c.tracker.Remove(rec.Name)
			c.store.Delete(rec.Name)
			continue
		}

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
				continue
			}
			c.tracker.Remove(rec.Name)
			c.store.Delete(rec.Name)
			continue
		}

		// The container is running. Trust the persisted phase only when it
		// is consistent: running stays running; cleaning resumes cleanup;
		// idle is retained only if the record was recently started (an idle
		// runner that has been running a long time with no job events is
		// ambiguous and becomes unknown).
		phase := persistedPhase
		var started time.Time
		if rec.StartedAt != "" {
			started, _ = time.Parse(time.RFC3339, rec.StartedAt)
		}
		if phase == reconcile.PhaseIdle && !started.IsZero() && time.Since(started) > c.cfg.RunnerIdleTimeout {
			// An idle record older than the idle timeout with a running
			// container is ambiguous after a restart: treat as unknown rather
			// than risk terminating a legitimate job.
			phase = reconcile.PhaseUnknown
		}
		if phase == reconcile.PhaseProvisioning {
			// Provisioning never completed before the crash; the container
			// exists and is running, so its true state is unknown.
			phase = reconcile.PhaseUnknown
		}
		if err := c.tracker.Recover(rec.Name, rec.ContainerID, phase, started); err != nil {
			c.logger.Warn("state recovery conflict", slog.String("runner", rec.Name), slog.String("error", err.Error()))
		}
	}

	// Adopt discovered containers not covered by persisted state.
	for _, summary := range managed {
		name := summary.Labels[docker.LabelRunner]
		containerID := summary.ID
		if name == "" {
			name = fmt.Sprintf("recovered-%s", shortID(containerID))
		}
		if _, tracked := c.tracker.Get(name); tracked {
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
				continue
			}
			c.tracker.Remove(name)
			c.store.Delete(name)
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
			continue
		}

		// A discovered running container with no persisted running state is
		// recovered as unknown, never idle: it may be executing a legitimate
		// job whose events were lost across the restart. GitHub delivers job
		// events for runners it believes are active, which resolves the
		// phase.
		phase := reconcile.PhaseUnknown
		if r, ok := c.tracker.Get(name); ok && r.Phase == reconcile.PhaseRunning {
			phase = reconcile.PhaseRunning
		}
		if err := c.tracker.Recover(name, containerID, phase, started); err != nil {
			c.logger.Warn("recovery conflict", slog.String("runner", name), slog.String("error", err.Error()))
			continue
		}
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

// drain performs graceful shutdown work within the shutdown deadline.
// Runners are never deleted during drain merely because they are classified
// idle: GitHub can assign a job to an idle runner at any moment, and the
// assignment may not be visible locally before the session closes. Deleting
// such a runner would terminate a legitimate job. Running and unknown-state
// runners are preserved; runners with pending cleanup are retried. The scale
// set is never deleted here. Stale containers left behind are reclaimed by
// the next controller start's recovery reconciliation.
func (c *Controller) drain(ctx context.Context) {
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.cfg.ShutdownTimeout)
	defer cancel()

	for name, r := range c.runnerSnapshot() {
		switch r.Phase {
		case reconcile.PhaseCleaning:
			// Resume pending cleanup: the container may still exist.
			c.logger.Info("completing pending cleanup during drain", slog.String("runner", name))
			if r.ContainerID != "" {
				if err := c.provision.Remove(drainCtx, r.ContainerID); err != nil {
					c.logger.Warn("failed to remove runner during drain",
						slog.String("runner", name),
						slog.String("error", c.registry.RedactError(err).Error()))
				}
			}
			c.tracker.Remove(name)
			c.store.Delete(name)
		case reconcile.PhaseIdle, reconcile.PhaseRunning, reconcile.PhaseUnknown:
			// Preserved: idle runners may acquire a job, running runners are
			// executing one, unknown runners cannot be classified safely.
			c.logger.Info("preserving runner during drain",
				slog.String("runner", name),
				slog.String("phase", r.Phase.String()))
		default:
		}
	}
	c.logger.Info("drain complete", slog.Int("runners_remaining", c.tracker.Total()))
}

func (c *Controller) runnerSnapshot() map[string]*reconcile.Runner {
	// Rebuild from the tracker's public API.
	return c.tracker.All()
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
