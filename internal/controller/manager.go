package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/docker/docker/api/types/container"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/docker"
	gh "github.com/xmrflipflop/github-runner-autoscaler/internal/github"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/reconcile"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/state"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/telemetry"
)

// DockerDaemon is the daemon-wide Docker surface the Manager needs (the
// shared *docker.Provisioner).
type DockerDaemon interface {
	EnsureImage(ctx context.Context) error
	// ListAll returns every managed container of this controller instance,
	// of every scale set, configured or not.
	ListAll(ctx context.Context) ([]container.Summary, error)
}

// ScaleSetDeps wires one configured scale set.
type ScaleSetDeps struct {
	Config config.ScaleSet
	// GitHub is the scale set's scoped client; nil in tests.
	GitHub *gh.Client
	// Provisioner is the scale set's view of the shared daemon.
	Provisioner RunnerProvisioner
}

// Deps wires the Manager.
type Deps struct {
	Config    *config.Config
	Daemon    DockerDaemon
	Store     *state.Store
	Registry  *security.SecretRegistry
	Logger    *slog.Logger
	Metrics   *telemetry.Metrics
	ScaleSets []ScaleSetDeps
}

// Manager coordinates every configured scale set within one controller
// process. It owns the single event loop that makes every lifecycle and
// capacity decision (listener messages of all scale sets and reconciliation
// ticks are processed strictly one at a time), the global scheduler that
// enforces the global and per-scale-set limits, startup recovery and
// ownership checks, readiness, and graceful shutdown.
type Manager struct {
	cfg      *config.Config
	daemon   DockerDaemon
	store    *state.Store
	registry *security.SecretRegistry
	logger   *slog.Logger
	metrics  *telemetry.Metrics
	pools    []*Controller

	requests          chan loopRequest
	loopStopped       chan struct{}
	reconcileInterval time.Duration
	shutdownCh        chan struct{}
	shutdownOnce      sync.Once
	readyCh           chan struct{}
	readyOnce         sync.Once

	// openSession opens a scale set's message session. Tests substitute
	// scripted sessions; production uses the scale set's GitHub client.
	openSession func(ctx context.Context, c *Controller) (messageSession, error)
	// sessionBackoff is the reconnect delay after a session ended.
	sessionBackoff func(attempt int) time.Duration

	// Owned by the event loop.
	cursor       int
	unattributed int

	mu            sync.Mutex
	dockerOK      bool
	stateOK       bool
	schedulerOK   bool
	loopHeartbeat time.Time
}

// loopRequest carries one unit of work (a listener message, a scale set
// resolution) into the event loop.
type loopRequest struct {
	fn   func() error
	done chan error
}

// NewManager builds the coordinator and one Controller per scale set, in
// configuration order.
func NewManager(d Deps) (*Manager, error) {
	if d.Config == nil || d.Daemon == nil || d.Store == nil || d.Registry == nil || d.Logger == nil {
		return nil, errors.New("controller: incomplete dependencies")
	}
	if len(d.ScaleSets) == 0 {
		return nil, errors.New("controller: no scale sets configured")
	}
	m := &Manager{
		cfg:               d.Config,
		daemon:            d.Daemon,
		store:             d.Store,
		registry:          d.Registry,
		logger:            d.Logger.With("component", "manager"),
		metrics:           d.Metrics,
		requests:          make(chan loopRequest),
		loopStopped:       make(chan struct{}),
		reconcileInterval: defaultReconcileInterval,
		shutdownCh:        make(chan struct{}),
		readyCh:           make(chan struct{}),
		sessionBackoff:    SessionBackoff,
		stateOK:           true,
		schedulerOK:       true,
	}
	m.openSession = m.githubSession
	seen := map[string]bool{}
	for _, sd := range d.ScaleSets {
		if seen[sd.Config.ID] {
			return nil, fmt.Errorf("controller: duplicate scale set id %q", sd.Config.ID)
		}
		seen[sd.Config.ID] = true
		if sd.Provisioner == nil {
			return nil, fmt.Errorf("controller: scale set %q has no provisioner", sd.Config.ID)
		}
		c := newController(m, sd.Config, sd.GitHub, sd.Provisioner)
		// The logger of a controller carries its scale set ID on every
		// entry; the manager's logger does not carry component=manager
		// into scale set entries.
		c.logger = d.Logger.With("component", "controller", "scale_set", sd.Config.ID)
		m.pools = append(m.pools, c)
	}
	return m, nil
}

// ScaleSets returns the scale set controllers in configuration order.
func (m *Manager) ScaleSets() []*Controller { return append([]*Controller(nil), m.pools...) }

// ScaleSet returns the controller of one scale set.
func (m *Manager) ScaleSet(id string) (*Controller, bool) {
	for _, c := range m.pools {
		if c.ss.ID == id {
			return c, true
		}
	}
	return nil, false
}

// ReconcileInterval returns the reconciliation tick interval of the event
// loop.
func (m *Manager) ReconcileInterval() time.Duration { return m.reconcileInterval }

// Readiness detail names reported by ReadinessDetails.
const (
	ReadyDocker    = "docker"
	ReadyEventLoop = "event_loop"
	ReadyState     = "state"
	ReadyScheduler = "scheduler"
	ReadyScaleSets = "scale_sets"
	// ReadyGitHubSession is the 1.x detail name, reported in legacy
	// environment mode only (one scale set: identical to scale_sets).
	ReadyGitHubSession = "github_session"
)

// ReadinessDetails reports the independent global readiness signals.
// Callers combine them with the startup latch (Ready):
//   - docker: the latest Docker operation (reconciliation, runner creation
//     or removal) succeeded. The daemon is shared by every scale set.
//   - event_loop: the single decision loop completed an iteration within
//     three reconcile intervals (it ticks every interval), so it is not
//     wedged.
//   - state: the latest persistent state write succeeded.
//   - scheduler: global capacity accounting is complete (no managed
//     container belongs to an unknown scale set) and the latest scheduling
//     pass could persist its provisioning intents.
//   - scale_sets: at least one scale set is healthy (resolved, with a
//     recently polling message session). Individual scale sets are
//     reported by ScaleSetHealth; an unhealthy scale set while others are
//     healthy is degraded readiness (Degraded), not unreadiness, so one
//     unavailable repository never causes restarts of the controller.
func (m *Manager) ReadinessDetails() map[string]bool {
	healthy := 0
	for _, c := range m.pools {
		if c.Health().Healthy() {
			healthy++
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	d := map[string]bool{
		ReadyDocker:    m.dockerOK,
		ReadyEventLoop: !m.loopHeartbeat.IsZero() && time.Since(m.loopHeartbeat) <= 3*m.reconcileInterval,
		ReadyState:     m.stateOK,
		ReadyScheduler: m.schedulerOK,
		ReadyScaleSets: healthy > 0,
	}
	if m.cfg.Source == config.SourceEnvironment {
		d[ReadyGitHubSession] = healthy > 0
	}
	return d
}

// ScaleSetHealth reports the health of every scale set by local ID.
func (m *Manager) ScaleSetHealth() map[string]ScaleSetHealth {
	out := make(map[string]ScaleSetHealth, len(m.pools))
	for _, c := range m.pools {
		out[c.ss.ID] = c.Health()
	}
	return out
}

// Degraded reports whether at least one scale set is unhealthy.
func (m *Manager) Degraded() bool {
	for _, c := range m.pools {
		if !c.Health().Healthy() {
			return true
		}
	}
	return false
}

func (m *Manager) setDockerOK(ok bool) {
	m.mu.Lock()
	m.dockerOK = ok
	m.mu.Unlock()
}

func (m *Manager) setStateOK(ok bool) {
	m.mu.Lock()
	m.stateOK = ok
	m.mu.Unlock()
}

func (m *Manager) setSchedulerOK(ok bool) {
	m.mu.Lock()
	m.schedulerOK = ok
	m.mu.Unlock()
}

func (m *Manager) beat() {
	m.mu.Lock()
	m.loopHeartbeat = time.Now()
	m.mu.Unlock()
}

// ShutdownRequested reports whether graceful shutdown has begun.
func (m *Manager) ShutdownRequested() bool {
	select {
	case <-m.shutdownCh:
		return true
	default:
		return false
	}
}

// beginShutdown stops admitting new provisioning for every scale set.
func (m *Manager) beginShutdown() {
	m.shutdownOnce.Do(func() { close(m.shutdownCh) })
}

// MarkReady marks the controller ready. It is idempotent and safe to call
// from any goroutine.
func (m *Manager) MarkReady() { m.readyOnce.Do(func() { close(m.readyCh) }) }

// Ready reports whether the controller completed its startup sequence
// (runner image verified, ownership checked and global capacity accounting
// restored from Docker and persistent state).
func (m *Manager) Ready() bool {
	select {
	case <-m.readyCh:
		return true
	default:
		return false
	}
}

// Run executes the startup sequence and serves until ctx is canceled:
//
//  1. verify the runner image;
//  2. recover: check ownership of every managed container and state
//     record (failing closed on runners of removed or re-identified scale
//     sets), migrate 1.x state, and restore every scale set's runners so
//     global capacity accounting is complete BEFORE any provisioning;
//  3. serve: run the event loop and one session supervisor per scale set.
//     Each supervisor resolves its remote scale set and keeps a message
//     session open, reconnecting with bounded exponential backoff and
//     jitter, independently of the other scale sets.
//
// It returns after draining within the configured shutdown timeout.
func (m *Manager) Run(ctx context.Context) error {
	if err := m.daemon.EnsureImage(ctx); err != nil {
		return err
	}
	if err := m.recover(ctx); err != nil {
		return fmt.Errorf("restart reconciliation failed: %w", err)
	}
	m.MarkReady()
	return m.serve(ctx)
}

// serve runs the event loop and the session supervisors until ctx is
// canceled, then shuts down. New provisioning stops first, the supervisors
// close their sessions, and the event loop is joined BEFORE drain, so no
// reconciliation pass can mutate state concurrently with drain or the final
// state write.
func (m *Manager) serve(ctx context.Context) error {
	loopCtx, stopLoop := context.WithCancel(ctx)
	defer stopLoop()
	go m.eventLoop(loopCtx)

	var wg sync.WaitGroup
	for _, c := range m.pools {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.supervise(ctx, c)
		}()
	}

	<-ctx.Done()
	// Stop admitting provisioning globally before anything else.
	m.beginShutdown()
	wg.Wait()
	stopLoop()
	<-m.loopStopped

	// Graceful shutdown: preserve running jobs, retry pending cleanup,
	// persist state. Never delete a scale set.
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.cfg.ShutdownTimeout)
	for _, c := range m.pools {
		c.drain(drainCtx)
	}
	cancel()
	if err := m.store.Flush(); err != nil {
		m.logger.Error("failed to persist final state", "error", m.registry.RedactError(err).Error())
	}
	return nil
}

// eventLoop is the controller's single decision-making goroutine. Listener
// messages of every scale set and periodic reconciliation are processed
// strictly one at a time, which orders provisioning, adoption, cleanup and
// capacity decisions across scale sets and leaves no window for two passes
// to act on the same runner or to reserve the same global capacity.
func (m *Manager) eventLoop(ctx context.Context) {
	defer close(m.loopStopped)
	ticker := time.NewTicker(m.reconcileInterval)
	defer ticker.Stop()
	m.beat()
	for {
		select {
		case <-ctx.Done():
			return
		case req := <-m.requests:
			req.done <- req.fn()
		case <-ticker.C:
			m.tick(ctx)
		}
		m.beat()
	}
}

// errLoopStopped is returned by do after the event loop has exited.
var errLoopStopped = errors.New("controller event loop stopped")

// do runs fn inside the event loop and waits for its result. It never
// blocks forever: it returns when ctx is done or the loop has stopped.
func (m *Manager) do(ctx context.Context, fn func() error) error {
	req := loopRequest{fn: fn, done: make(chan error, 1)}
	select {
	case m.requests <- req:
	case <-ctx.Done():
		return ctx.Err()
	case <-m.loopStopped:
		return errLoopStopped
	}
	return <-req.done
}

// Scale hands one poll result of this scale set to the event loop and waits
// for it to be processed. It must only be called while the Manager serves.
func (c *Controller) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	return c.mgr.do(ctx, func() error { return c.handleMessage(ctx, msg) })
}

// tick performs one reconciliation pass over every scale set, refreshes
// global capacity accounting, and runs a global scheduling pass from the
// last statistics so failed provisioning is retried without new messages.
func (m *Manager) tick(ctx context.Context) {
	if m.ShutdownRequested() {
		return
	}
	for _, c := range m.pools {
		c.tick(ctx)
	}
	m.refreshUnattributed(ctx)
	if err := m.schedule(ctx); err != nil {
		m.logger.Warn("periodic capacity reconciliation failed",
			"error", m.registry.RedactError(err).Error())
	}
}

// refreshUnattributed counts managed containers of this instance that no
// configured scale set owns. Startup refuses to run with such containers;
// one appearing at runtime holds global capacity and blocks provisioning
// until resolved.
func (m *Manager) refreshUnattributed(ctx context.Context) {
	listCtx, cancel := context.WithTimeout(ctx, dockerListTimeout)
	all, err := m.daemon.ListAll(listCtx)
	cancel()
	if err != nil {
		m.setDockerOK(false)
		return
	}
	n := 0
	for _, s := range all {
		if m.owner(s.Labels) == nil {
			n++
			m.logger.Error("managed container belongs to no configured scale set; it holds global capacity and provisioning is blocked until it is resolved",
				slog.String("container", shortID(s.ID)),
				slog.String("scale_set_label", s.Labels[docker.LabelLocalID]))
		}
	}
	m.unattributed = n
}

// owner returns the scale set owning a container, or nil.
func (m *Manager) owner(labels map[string]string) *Controller {
	for _, c := range m.pools {
		if c.provision.Owns(labels) {
			return c
		}
	}
	return nil
}

// poolState returns the scheduler's view of one scale set.
func (m *Manager) poolState(c *Controller) reconcile.PoolState {
	counts := c.tracker.CountByPhase()
	stats := c.statistics()
	backingOff, failures, backoff := c.inBackoff()
	c.mu.Lock()
	resolved := c.scaleSetID != 0
	sessionDown := c.sessionDown
	c.mu.Unlock()
	shutdown := m.ShutdownRequested()
	physical := c.tracker.Physical()
	ps := reconcile.PoolState{
		ID:                        c.ss.ID,
		MaxRunners:                c.ss.MaxRunners,
		MinIdleRunners:            c.ss.MinIdleRunners,
		MaxConcurrentProvisioning: c.ss.MaxConcurrentProvisioning,
		Physical:                  physical,
		InFlight:                  c.tracker.InFlight(),
		Serving:                   physical - c.tracker.CleaningWithContainer(),
		Idle:                      counts[reconcile.PhaseIdle],
		DemandKnown:               stats != nil,
		Eligible:                  resolved && stats != nil && !sessionDown && !backingOff && !shutdown && m.unattributed == 0,
		Advertisable:              resolved && !sessionDown && !shutdown,
	}
	if stats != nil {
		ps.Assigned = stats.TotalAssignedJobs
	}
	if backingOff && ps.DemandKnown && c.policyDesired(ps.Assigned) > physical {
		c.logger.Warn("provisioning backing off after consecutive failures",
			slog.Int("consecutive_failures", failures),
			slog.String("retry_in", backoff.String()))
	}
	return ps
}

// schedule runs one global scheduling pass inside the event loop: it
// computes the plan (reconcile.Schedule), withdraws idle warm-pool runners
// selected to yield capacity, provisions the granted runners, updates the
// capacity every message session advertises, and persists state.
//
// Reservation is atomic across scale sets: the pass runs in the single
// event loop and every grant becomes a provisioning record (counted as
// physical) before the next decision, so concurrent listener messages can
// never reserve the same capacity twice.
func (m *Manager) schedule(ctx context.Context) error {
	states := make([]reconcile.PoolState, len(m.pools))
	for i, c := range m.pools {
		states[i] = m.poolState(c)
	}
	limits := reconcile.GlobalLimits{
		MaxRunners:                m.cfg.Global.MaxRunners,
		MaxConcurrentProvisioning: m.cfg.Global.MaxConcurrentProvisioning,
		Unattributed:              m.unattributed,
	}
	plan := reconcile.Schedule(states, limits, m.cursor)
	m.cursor = plan.Cursor
	if plan.OverCapacity > 0 {
		m.logger.Warn("physical runners exceed the global limit (reduced configuration); provisioning is paused and idle warm-pool runners are withdrawn; running jobs are preserved",
			slog.Int("physical", plan.TotalPhysical),
			slog.Int("max_runners", limits.MaxRunners),
			slog.Int("over_capacity", plan.OverCapacity))
	}
	for i, c := range m.pools {
		if states[i].Physical > c.ss.MaxRunners {
			c.logger.Warn("physical runners exceed the scale set limit (reduced configuration); provisioning is paused for this scale set; running jobs are preserved",
				slog.Int("physical", states[i].Physical),
				slog.Int("max_runners", c.ss.MaxRunners))
		}
	}

	yields := 0
	for i, n := range plan.Yield {
		if n > 0 && !m.ShutdownRequested() {
			yields += m.pools[i].yieldIdle(ctx, n)
		}
	}

	var failure error
	grants := 0
	for k := range m.pools {
		// Execute grants in round-robin order from the previous cursor.
		i := (plan.Cursor + k) % len(m.pools)
		c := m.pools[i]
		for range plan.Grants[i] {
			if m.ShutdownRequested() {
				break
			}
			ok, err := c.provisionOne(ctx)
			if err != nil {
				failure = err
				break
			}
			if !ok {
				break
			}
			grants++
		}
		if failure != nil {
			break
		}
	}
	if failure != nil {
		m.metrics.IncSchedulerFailure()
		m.setSchedulerOK(false)
	} else {
		m.setSchedulerOK(m.unattributed == 0)
	}

	// Advertise from the state after this pass (grants that failed are not
	// counted).
	for i, c := range m.pools {
		states[i] = m.poolState(c)
	}
	adv := reconcile.Advertise(states, limits, m.cursor)
	for i, c := range m.pools {
		c.setAdvertised(adv[i])
	}
	m.updateMetrics(states, adv, plan, grants, yields)

	if err := m.store.Flush(); err != nil {
		m.setStateOK(false)
		if failure == nil {
			failure = fmt.Errorf("failed to persist state: %w", err)
		}
	} else {
		m.setStateOK(true)
	}
	return failure
}

func (m *Manager) updateMetrics(states []reconcile.PoolState, adv []int, plan reconcile.Plan, grants, yields int) {
	if m.metrics == nil {
		return
	}
	g := telemetry.GlobalSnapshot{MaxRunners: m.cfg.Global.MaxRunners, Unattributed: m.unattributed, ScaleSets: len(m.pools)}
	g.Physical = m.unattributed
	var desired, idle, running, provisioning int
	for i, c := range m.pools {
		counts := c.tracker.CountByPhase()
		phases := map[string]int{}
		for p, n := range counts {
			phases[p.String()] += n
		}
		d := 0
		if states[i].DemandKnown {
			d = c.policyDesired(states[i].Assigned)
		}
		h := c.Health()
		if h.Healthy() {
			g.ScaleSetsHealthy++
		}
		c.metrics.Set(telemetry.ScaleSetSnapshot{
			MaxRunners:             c.ss.MaxRunners,
			Desired:                d,
			Physical:               states[i].Physical,
			Phases:                 phases,
			AssignedJobs:           states[i].Assigned,
			Advertised:             adv[i],
			SessionHealthy:         h.Session,
			Resolved:               h.Resolved,
			PendingDeregistrations: len(c.pendingDeregister),
		})
		g.Physical += states[i].Physical
		g.Reservations += states[i].InFlight
		g.ActiveJobs += counts[reconcile.PhaseRunning]
		desired += d
		idle += counts[reconcile.PhaseIdle]
		running += counts[reconcile.PhaseRunning]
		provisioning += counts[reconcile.PhaseProvisioning]
	}
	g.Available = g.MaxRunners - g.Physical
	if g.Available < 0 {
		g.OverCapacity = -g.Available
	}
	g.PendingDemand = plan.PendingJobDemand
	m.metrics.SetGlobal(g)
	m.metrics.SetGauges(desired, idle, running, provisioning)
	m.metrics.RecordSchedulerPass(grants, yields, plan.BlockedJobDemand)
}

// recover performs startup reconciliation across all scale sets before any
// listener starts, so global capacity accounting is complete before the
// first provisioning decision:
//
//   - state sections of scale sets no longer configured must be empty (they
//     are then dropped); 1.x state is migrated to the scale set adopting
//     legacy runners;
//   - a local ID whose recorded remote identity (scope or name) changed
//     while it still owns runners is refused: ownership is never transferred
//     silently;
//   - every managed container must belong to exactly one configured scale
//     set;
//   - then each scale set reconciles its state against its containers.
//
// Any ownership problem fails startup with actionable instructions; nothing
// is removed and nothing is provisioned.
func (m *Manager) recover(ctx context.Context) error {
	listCtx, cancel := context.WithTimeout(ctx, dockerListTimeout)
	all, err := m.daemon.ListAll(listCtx)
	cancel()
	if err != nil {
		m.setDockerOK(false)
		return err
	}
	m.setDockerOK(true)

	var problems []string
	configured := map[string]*Controller{}
	for _, c := range m.pools {
		configured[c.ss.ID] = c
	}
	var adopter *Controller
	for _, c := range m.pools {
		if c.ss.AdoptLegacyRunners {
			adopter = c
		}
	}

	recorded := map[string]int{}
	for _, id := range m.store.ScaleSetIDs() {
		sec, _ := m.store.Section(id)
		c, ok := configured[id]
		if !ok {
			if sec.Empty() {
				_ = m.store.DropSection(id)
				m.logger.Info("dropping empty state of a scale set that is no longer configured", slog.String("scale_set", id))
				continue
			}
			problems = append(problems, fmt.Sprintf(
				"state records %d runner(s) and %d pending deregistration(s) of scale set %q, which is no longer configured: "+
					"restore its entry in the configuration with max_runners: 0 to drain it, then remove it once it owns no runners",
				len(sec.Runners), len(sec.PendingDeregistrations), id))
			continue
		}
		if sec.GitHubURL == "" {
			continue
		}
		if sec.GitHubURL != c.ss.Scope.Key() || !strings.EqualFold(sec.Name, c.ss.Name) {
			if !sec.Empty() {
				problems = append(problems, fmt.Sprintf(
					"scale set %q was bound to %s (scale set %q) and still owns runners, but is now configured for %s (scale set %q): "+
						"changing the identity of a local id never transfers ownership. Restore the previous github_url/name and drain it "+
						"(max_runners: 0), or give the new scale set a new id",
					id, sec.GitHubURL, sec.Name, c.ss.Scope.Key(), c.ss.Name))
				continue
			}
			m.logger.Info("scale set identity changed while it owned nothing; recording the new identity",
				slog.String("scale_set", id), slog.String("previous", sec.GitHubURL+"#"+sec.Name))
			m.store.SetIdentity(id, state.Identity{GitHubURL: c.ss.Scope.Key(), Name: c.ss.Name})
			continue
		}
		recorded[id] = sec.RemoteID
	}

	if legacy, ok := m.store.Legacy(); ok {
		if adopter == nil {
			problems = append(problems, fmt.Sprintf(
				"state written by a single-scale-set (1.x) controller references %d runner(s) and %d pending deregistration(s): "+
					"set adopt_legacy_runners: true on the scale set that the 1.x deployment managed (same github_url and name)",
				len(legacy.Runners), len(legacy.PendingDeregistrations)))
		} else {
			m.store.AdoptLegacy(adopter.ss.ID)
			m.logger.Info("migrated single-scale-set state to the scale set adopting legacy runners",
				slog.String("scale_set", adopter.ss.ID),
				slog.Int("runners", len(legacy.Runners)),
				slog.Int("pending_deregistrations", len(legacy.PendingDeregistrations)))
		}
	}

	for _, s := range all {
		owners := 0
		for _, c := range m.pools {
			if c.provision.Owns(s.Labels) {
				owners++
			}
		}
		if owners == 1 {
			continue
		}
		local := s.Labels[docker.LabelLocalID]
		runner := s.Labels[docker.LabelRunner]
		switch {
		case owners > 1:
			problems = append(problems, fmt.Sprintf("container %s (runner %q) is claimed by more than one scale set", shortID(s.ID), runner))
		case local == "":
			problems = append(problems, fmt.Sprintf(
				"container %s (runner %q) was created by a single-scale-set (1.x) controller and no scale set adopts legacy runners: "+
					"set adopt_legacy_runners: true on the scale set that the 1.x deployment managed",
				shortID(s.ID), runner))
		case configured[local] != nil:
			problems = append(problems, fmt.Sprintf(
				"container %s (runner %q) of scale set %q is labelled for %s, but the scale set is now configured for %s: "+
					"changing the identity of a local id never transfers ownership; restore the previous github_url and drain it first",
				shortID(s.ID), runner, local, s.Labels[docker.LabelGitHubURL], configured[local].ss.Scope.Key()))
		default:
			problems = append(problems, fmt.Sprintf(
				"container %s (runner %q) belongs to scale set %q, which is no longer configured: "+
					"restore its entry with max_runners: 0 to drain it, then remove it once it owns no runners",
				shortID(s.ID), runner, local))
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return fmt.Errorf("refusing to start: runner ownership cannot be established unambiguously, so global capacity accounting would be incomplete "+
			"(no runner was removed and none will be provisioned; see docs/operations.md \"Adding, draining and removing scale sets\"):\n  - %s",
			strings.Join(problems, "\n  - "))
	}

	for _, c := range m.pools {
		m.store.SetIdentity(c.ss.ID, state.Identity{GitHubURL: c.ss.Scope.Key(), Name: c.ss.Name, RemoteID: recorded[c.ss.ID]})
	}
	for _, c := range m.pools {
		if err := c.recover(ctx); err != nil {
			return fmt.Errorf("scale set %q: %w", c.ss.ID, err)
		}
	}
	m.unattributed = 0
	if err := m.store.Flush(); err != nil {
		m.setStateOK(false)
		return err
	}
	return nil
}

// resolve records the remote scale set discovered for this scale set. It
// runs inside the event loop. It refuses (fails closed, the supervisor
// retries with backoff and the scale set stays unhealthy) when the scale set
// still owns runners registered to a different remote scale set: a remote
// scale set that was deleted and recreated, or legacy containers of another
// scale set.
func (c *Controller) resolve(ctx context.Context, rs *scaleset.RunnerScaleSet) error {
	if rs == nil || rs.ID == 0 {
		return errors.New("scale set registration returned no scale set")
	}
	sec, _ := c.mgr.store.Section(c.ss.ID)
	owns := c.tracker.Total() > 0 || len(c.pendingDeregister) > 0
	if sec.RemoteID != 0 && sec.RemoteID != rs.ID && owns {
		return fmt.Errorf("remote scale set %q is now id %d, but this scale set still owns runners registered to id %d; "+
			"the remote scale set was replaced. Drain the runners first (they are preserved and still counted), or remove them manually after confirming no job runs",
			c.ss.Name, rs.ID, sec.RemoteID)
	}
	listCtx, cancel := context.WithTimeout(ctx, dockerListTimeout)
	managed, err := c.provision.ListManaged(listCtx)
	cancel()
	if err != nil {
		c.setDockerOK(false)
		return fmt.Errorf("cannot verify container ownership: %w", c.registry.RedactError(err))
	}
	want := strconv.Itoa(rs.ID)
	for _, s := range managed {
		if l := s.Labels[docker.LabelScaleSet]; l != "" && l != want {
			return fmt.Errorf("container %s (runner %q) is labelled for remote scale set %s, but %q resolved to %d; refusing to adopt it",
				shortID(s.ID), s.Labels[docker.LabelRunner], l, c.ss.Name, rs.ID)
		}
	}

	c.mu.Lock()
	c.scaleSetID = rs.ID
	c.scaleSetName = rs.Name
	c.resolveError = ""
	c.mu.Unlock()
	if c.setSystemID != nil {
		c.setSystemID(rs.ID)
	}
	if sp, ok := c.provision.(interface{ SetScaleSetIdentity(int, string) }); ok {
		sp.SetScaleSetIdentity(rs.ID, rs.Name)
	}
	c.mgr.store.SetIdentity(c.ss.ID, state.Identity{GitHubURL: c.ss.Scope.Key(), Name: c.ss.Name, RemoteID: rs.ID})
	if err := c.store.Flush(); err != nil {
		c.logger.Warn("failed to persist the scale set identity; continuing",
			slog.String("error", c.registry.RedactError(err).Error()))
	}
	c.logger.Info("scale set ready",
		slog.Int("scale_set_id", rs.ID),
		slog.String("name", rs.Name),
		slog.String("github_url", c.ss.Scope.URL))
	return nil
}
