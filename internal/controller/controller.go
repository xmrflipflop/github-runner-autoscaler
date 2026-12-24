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
}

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

	scaler := &scaler{ctrl: c}

	runErr := l.Run(ctx, scaler)
	if errors.Is(runErr, context.Canceled) {
		runErr = nil
	}

	// Graceful shutdown: stop provisioning, preserve running jobs, remove
	// idle runners, persist state. Never delete the scale set.
	c.beginShutdown()
	c.drain(ctx)
	_ = c.store.Flush()

	return runErr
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
		if err := c.scaleTo(ctx, stats.TotalAssignedJobs+stats.TotalRunningJobs); err != nil {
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

func lastAssigned(stats *scaleset.RunnerScaleSetStatistic) int {
	if stats == nil {
		return 0
	}
	return stats.TotalAssignedJobs + stats.TotalRunningJobs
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
	if err := c.tracker.Move(job.RunnerName, reconcile.PhaseCleaning); err != nil {
		c.logger.Warn("lifecycle transition rejected",
			slog.String("runner", job.RunnerName),
			slog.String("error", err.Error()))
		return nil
	}
	if err := c.provision.Remove(ctx, r.ContainerID); err != nil {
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
// authoritative GitHub statistics.
func (c *Controller) scaleTo(ctx context.Context, assignedJobs int) error {
	desired := c.policyDesired(assignedJobs)
	current := c.tracker.Total()
	c.logger.Info("capacity check",
		slog.Int("assigned_jobs", assignedJobs),
		slog.Int("desired", desired),
		slog.Int("current", current),
		slog.Int("in_flight", c.tracker.InFlight()),
	)

	gap := desired - current - c.tracker.InFlight()
	if gap <= 0 {
		return nil
	}
	if gap > c.cfg.MaxConcurrentP {
		gap = c.cfg.MaxConcurrentP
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
			_ = c.tracker.Move(name, reconcile.PhaseFailed)
			c.metrics.IncFailedStart()
			c.logger.Error("JIT config generation failed",
				slog.String("runner", name),
				slog.String("error", c.registry.RedactError(err).Error()))
			continue
		}
		containerID, err := c.provision.CreateRunner(ctx, name, jit, "")
		if err != nil {
			_ = c.tracker.Move(name, reconcile.PhaseFailed)
			c.metrics.IncFailedStart()
			c.logger.Error("runner provisioning failed",
				slog.String("runner", name),
				slog.String("error", c.registry.RedactError(err).Error()))
			continue
		}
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

func (c *Controller) policyDesired(assignedJobs int) int {
	policy := reconcile.CapacityPolicy{
		MaxRunners:     c.cfg.MaxRunners,
		MinIdleRunners: c.cfg.MinIdleRunners,
	}
	return policy.Desired(assignedJobs, c.tracker.InFlight()) + c.tracker.InFlight()
}

// reapExpired removes idle runners past the idle timeout and runners past
// the maximum lifetime, releasing capacity.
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
		c.removeRunner(ctx, name)
	}
	for _, name := range c.tracker.RegistrationTimeoutExceeded(c.cfg.RunnerRegistrationTimeout, now) {
		if _, ok := c.tracker.Get(name); !ok {
			continue
		}
		c.logger.Warn("runner exceeded registration timeout; removing", slog.String("runner", name))
		c.removeRunner(ctx, name)
	}
	_ = stats
}

func (c *Controller) removeRunner(ctx context.Context, name string) {
	r, ok := c.tracker.Get(name)
	if !ok {
		return
	}
	if err := c.tracker.Move(name, reconcile.PhaseCleaning); err != nil {
		c.logger.Warn("lifecycle transition rejected", slog.String("runner", name), slog.String("error", err.Error()))
		return
	}
	if r.ContainerID != "" {
		if err := c.provision.Remove(ctx, r.ContainerID); err != nil {
			c.logger.Error("failed to remove runner container",
				slog.String("runner", name),
				slog.String("error", c.registry.RedactError(err).Error()))
			return
		}
	}
	c.tracker.Remove(name)
	c.store.Delete(name)
	_ = c.store.Flush()
}

// recover performs restart reconciliation:
//  1. discover containers owned by this instance,
//  2. re-adopt healthy ones (tracked state or Docker labels),
//  3. remove confirmed stale containers,
//  4. resume autoscaling.
//
// Healthy running containers are preserved; where state cannot be
// determined safely, containers are retained and retried on the next pass.
func (c *Controller) recover(ctx context.Context) error {
	managed, err := c.provision.ListManaged(ctx)
	if err != nil {
		return err
	}

	// Restore persisted tracking where available.
	for _, rec := range c.store.Runners() {
		phase := reconcile.PhaseIdle
		switch rec.Phase {
		case state.PhaseProvisioning:
			phase = reconcile.PhaseProvisioning
		case state.PhaseRunning:
			phase = reconcile.PhaseRunning
		case state.PhaseCleaning:
			phase = reconcile.PhaseCleaning
		}
		var started time.Time
		if rec.StartedAt != "" {
			started, _ = time.Parse(time.RFC3339, rec.StartedAt)
		}
		if err := c.tracker.Recover(rec.Name, rec.ContainerID, phase, started); err != nil {
			c.logger.Warn("state recovery conflict", slog.String("runner", rec.Name), slog.String("error", err.Error()))
		}
	}

	for _, summary := range managed {
		name := summary.Labels[docker.LabelRunner]
		containerID := summary.ID
		if name == "" {
			name = fmt.Sprintf("recovered-%s", shortID(containerID))
		}

		running := summary.State == "running"
		if !running {
			// Exited or dead containers owned by us are stale: remove them.
			c.logger.Info("removing stale runner container",
				slog.String("container", shortID(containerID)),
				slog.String("state", string(summary.State))) //nolint:unconvert // SDK string type
			if err := c.provision.Remove(ctx, containerID); err != nil {
				c.logger.Error("failed to remove stale container",
					slog.String("container", shortID(containerID)),
					slog.String("error", c.registry.RedactError(err).Error()))
			}
			c.tracker.Remove(name)
			c.store.Delete(name)
			continue
		}

		started, err := c.provision.StartedAt(ctx, containerID)
		if err != nil {
			c.logger.Warn("cannot determine runner state; retaining container",
				slog.String("container", shortID(containerID)),
				slog.String("error", c.registry.RedactError(err).Error()))
			continue
		}

		// Decide phase from elapsed time and tracker knowledge. Without job
		// event history after a restart we treat running containers as idle
		// unless tracked as running; GitHub will deliver job events for
		// runners it believes are active.
		phase := reconcile.PhaseIdle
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

// drain removes idle runners within the shutdown deadline, preserving
// running jobs. The scale set is never deleted here.
func (c *Controller) drain(ctx context.Context) {
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.cfg.ShutdownTimeout)
	defer cancel()

	for name, r := range c.runnerSnapshot() {
		switch r.Phase {
		case reconcile.PhaseIdle:
			c.logger.Info("draining idle runner", slog.String("runner", name))
			if err := c.provision.Remove(drainCtx, r.ContainerID); err != nil {
				c.logger.Warn("failed to remove idle runner during drain",
					slog.String("runner", name),
					slog.String("error", c.registry.RedactError(err).Error()))
			}
		case reconcile.PhaseRunning:
			c.logger.Info("preserving running runner during drain", slog.String("runner", name))
		default:
		}
	}
	c.logger.Info("drain complete", slog.Int("runners_remaining", c.tracker.Total()))
}

func (c *Controller) runnerSnapshot() map[string]*reconcile.Runner {
	// Rebuild from tracker internals via public API.
	out := map[string]*reconcile.Runner{}
	for _, rec := range c.store.Runners() {
		if r, ok := c.tracker.Get(rec.Name); ok {
			out[rec.Name] = r
		}
	}
	return out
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
