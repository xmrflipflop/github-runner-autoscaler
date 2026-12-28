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
	"sync/atomic"
	"time"

	"github.com/actions/scaleset"
	"github.com/docker/docker/api/types/container"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/docker"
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
	// GitHub is the scale set's scoped GitHub side (*gh.Client); nil in
	// unit tests.
	GitHub GitHubScaleSet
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
	// ReconcileInterval overrides the reconciliation tick interval (0 =
	// default, 30s). Used by tests.
	ReconcileInterval time.Duration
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

	// githubPassBudget bounds the time one scale set's maintenance GitHub
	// calls (status lookups, deregistrations) may take in one event-loop
	// operation; the remaining calls are deferred to a later pass so one
	// slow scope cannot monopolise the shared loop.
	githubPassBudget time.Duration

	// admission serialises poll commitments with the scheduler's
	// advertisement updates (see admissionCoordinator).
	admission admissionCoordinator

	// Owned by the event loop.
	cursor      int
	probeCursor int
	tickStart   int
	leases      reconcile.ProbeLeases
	// Global physical accounting from the latest complete inventory:
	// unattributed counts containers no tracker represents (quarantined
	// plus untracked), untracked those of them attributed to a scale set
	// (also charged to its own limit), quarantined those whose ownership
	// cannot be verified.
	unattributed int
	quarantined  int
	untracked    map[string]int
	// inventoryCurrent reports that accounting was refreshed from a
	// complete inventory in the current pass; removed holds containers
	// confirmed removed since that inventory was taken.
	inventoryCurrent bool
	removed          map[string]bool
	quarantineSeen   map[string]bool

	backlog atomic.Int32

	mu            sync.Mutex
	dockerOK      bool
	inventoryOK   bool
	stateOK       bool
	schedulerOK   bool
	loopHeartbeat time.Time
}

// defaultGitHubPassBudget is the default githubPassBudget.
const defaultGitHubPassBudget = 20 * time.Second

// probeLeaseMax bounds how long a probe lease lasts when its holder does
// not complete a long poll (a long poll returns within about a minute).
const probeLeaseMax = 3 * time.Minute

// Event-loop operation kinds (metrics label values).
const (
	opMessage = telemetry.OpMessage
	opTick    = telemetry.OpTick
	opControl = telemetry.OpControl
)

// loopRequest carries one unit of work (a listener message, a scale set
// resolution) into the event loop.
type loopRequest struct {
	kind   string
	queued time.Time
	fn     func() error
	done   chan error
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
		githubPassBudget:  defaultGitHubPassBudget,
		stateOK:           true,
		schedulerOK:       true,
		untracked:         map[string]int{},
		removed:           map[string]bool{},
		quarantineSeen:    map[string]bool{},
	}
	if d.ReconcileInterval > 0 {
		m.reconcileInterval = d.ReconcileInterval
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
//   - scheduler: global capacity accounting is complete (the latest Docker
//     inventory succeeded and no container is quarantined) and the latest
//     scheduling pass could persist its provisioning intents.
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

func (m *Manager) stateHealthy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stateOK
}

// stateWriteFailed marks persistent state unhealthy immediately: new
// provisioning is blocked until a write succeeds again.
func (m *Manager) stateWriteFailed(err error) {
	m.setStateOK(false)
	m.metrics.IncStateWriteFailure()
	m.logger.Error("persistent state write failed; new provisioning is blocked until state is writable again (running jobs are preserved, safe cleanup continues)",
		slog.String("error", m.registry.RedactError(err).Error()))
}

func (m *Manager) setInventoryOK(ok bool) {
	m.mu.Lock()
	m.inventoryOK = ok
	m.mu.Unlock()
	if ok {
		m.setDockerOK(true)
	} else {
		m.setDockerOK(false)
		m.metrics.IncDockerFailure()
	}
}

func (m *Manager) inventoryValid() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.inventoryOK
}

// noteRemoved records a container confirmed removed since the pass's
// inventory, so accounting does not count it any more.
func (m *Manager) noteRemoved(id string) { m.removed[id] = true }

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
			start := time.Now()
			err := req.fn()
			m.metrics.ObserveEventLoop(req.kind, start.Sub(req.queued), time.Since(start))
			req.done <- err
		case t := <-ticker.C:
			start := time.Now()
			m.tick(ctx)
			m.metrics.ObserveEventLoop(opTick, start.Sub(t), time.Since(start))
		}
		m.beat()
	}
}

// errLoopStopped is returned by do after the event loop has exited.
var errLoopStopped = errors.New("controller event loop stopped")

// do runs fn inside the event loop and waits for its result. It never
// blocks forever: it returns when ctx is done or the loop has stopped.
//
// The number of operations waiting for the loop is exported as the
// event_loop_backlog metric, and every operation's queue wait and run time
// as histograms (bounded label: the operation kind).
func (m *Manager) do(ctx context.Context, kind string, fn func() error) error {
	req := loopRequest{kind: kind, queued: time.Now(), fn: fn, done: make(chan error, 1)}
	m.metrics.SetEventLoopBacklog(int(m.backlog.Add(1)))
	defer func() { m.metrics.SetEventLoopBacklog(int(m.backlog.Add(-1))) }()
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
	return c.mgr.do(ctx, opMessage, func() error { return c.handleMessage(ctx, msg) })
}

// tick performs one reconciliation pass: it takes ONE shared Docker
// inventory, reconciles every scale set against its share of it (in a
// rotating order, so no scale set is always served last), restores global
// physical accounting from the same inventory, and runs a global
// scheduling pass from the last statistics so failed provisioning is
// retried without new messages. When the inventory cannot be taken, Docker
// state is not reconciled, existing runners are preserved, and provisioning
// and new admission are blocked until an inventory succeeds again.
func (m *Manager) tick(ctx context.Context) {
	if m.ShutdownRequested() {
		return
	}
	inv, err := m.takeInventory(ctx)
	if err != nil {
		m.logger.Warn("Docker inventory failed; provisioning is blocked until it succeeds again (existing runners are preserved)",
			slog.String("error", m.registry.RedactError(err).Error()))
	}
	n := len(m.pools)
	for k := range n {
		i := (m.tickStart + k) % n
		var share []container.Summary
		if err == nil {
			share = inv.perPool[i]
		}
		m.pools[i].tick(ctx, share, err == nil)
	}
	m.tickStart = (m.tickStart + 1) % n
	if err == nil {
		m.account(inv)
		m.inventoryCurrent = true
	}
	if err := m.schedule(ctx); err != nil {
		m.logger.Warn("periodic capacity reconciliation failed",
			"error", m.registry.RedactError(err).Error())
	}
	m.inventoryCurrent = false
}

// inventory is one complete listing of this instance's managed containers,
// attributed to scale sets.
type inventory struct {
	all []container.Summary
	// perPool[i] holds the containers attributed to m.pools[i] (owned or
	// unverified, claimed by no other scale set, conflicting with none).
	perPool [][]container.Summary
	// owner maps a container ID to its scale set index (-1: quarantined).
	owner map[string]int
	// quarantined lists the containers that cannot be attributed, with the
	// reason.
	quarantined []quarantine
}

type quarantine struct {
	summary container.Summary
	reason  string
}

// takeInventory lists every managed container of this instance once and
// attributes it. It records inventory validity.
func (m *Manager) takeInventory(ctx context.Context) (inventory, error) {
	listCtx, cancel := context.WithTimeout(ctx, dockerListTimeout)
	all, err := m.daemon.ListAll(listCtx)
	cancel()
	if err != nil {
		m.setInventoryOK(false)
		return inventory{}, err
	}
	m.setInventoryOK(true)
	m.removed = map[string]bool{}
	return m.attribute(all), nil
}

// attribute classifies every container against every scale set. A
// container is attributed to a scale set only when exactly one scale set
// owns it (verified or pending remote verification) and none reports a
// conflict; everything else is quarantined. Each scale set's quarantined
// count is the number of quarantined containers claiming it.
func (m *Manager) attribute(all []container.Summary) inventory {
	inv := inventory{all: all, perPool: make([][]container.Summary, len(m.pools)), owner: map[string]int{}}
	claims := make([]int, len(m.pools))
	for _, s := range all {
		owners, conflicts := []int{}, []int{}
		for i, c := range m.pools {
			switch c.provision.Classify(s.Labels) {
			case docker.Owned, docker.Unverified:
				owners = append(owners, i)
			case docker.Conflict:
				conflicts = append(conflicts, i)
			}
		}
		if len(owners) == 1 && len(conflicts) == 0 {
			inv.perPool[owners[0]] = append(inv.perPool[owners[0]], s)
			inv.owner[s.ID] = owners[0]
			continue
		}
		inv.owner[s.ID] = -1
		inv.quarantined = append(inv.quarantined, quarantine{summary: s, reason: m.quarantineReason(s, owners, conflicts)})
		for _, i := range append(owners, conflicts...) {
			claims[i]++
		}
	}
	for i, c := range m.pools {
		c.quarantined = claims[i]
	}
	return inv
}

// quarantineReason explains why a container cannot be attributed, with the
// manual recovery action.
func (m *Manager) quarantineReason(s container.Summary, owners, conflicts []int) string {
	local := s.Labels[docker.LabelLocalID]
	switch {
	case len(owners) > 1:
		return "it is claimed by more than one scale set"
	case len(conflicts) > 0:
		c := m.pools[conflicts[0]]
		var missing []string
		for _, l := range []string{docker.LabelGitHubURL, docker.LabelScaleSet, docker.LabelScaleSetName, docker.LabelRunner} {
			if s.Labels[l] == "" && (l != docker.LabelGitHubURL || local != "") {
				missing = append(missing, l)
			}
		}
		detail := fmt.Sprintf("labelled github-url=%q scale-set-id=%q scale-set-name=%q, expected %s, remote id %d, name %q",
			s.Labels[docker.LabelGitHubURL], s.Labels[docker.LabelScaleSet], s.Labels[docker.LabelScaleSetName],
			c.ss.Scope.Key(), c.expectedRemoteID(), c.ss.Name)
		if len(missing) > 0 {
			detail = "missing " + strings.Join(missing, ", ") + "; " + detail
		}
		if local == "" {
			return fmt.Sprintf("it has no local scale set ID but does not match the legacy (1.x) scale set adopted by %q (%s)", c.ss.ID, detail)
		}
		if u := s.Labels[docker.LabelGitHubURL]; u != "" && u != c.ss.Scope.Key() {
			return fmt.Sprintf("it is labelled for scale set %q at %s, but that scale set is now configured for %s: changing the identity of a local id never transfers ownership; restore the previous github_url and drain it first",
				c.ss.ID, u, c.ss.Scope.Key())
		}
		return fmt.Sprintf("its ownership labels are incomplete or conflict with scale set %q (%s)", c.ss.ID, detail)
	case local == "":
		return "it was created by a single-scale-set (1.x) controller and no scale set adopts legacy runners: set adopt_legacy_runners: true on the scale set that the 1.x deployment managed"
	default:
		return fmt.Sprintf("it belongs to scale set %q, which is no longer configured: restore its entry with max_runners: 0 to drain it, then remove it once it owns no runners", local)
	}
}

// account restores global physical accounting from a complete inventory
// AFTER the scale sets reconciled against it: every container that no
// tracker record represents is counted - quarantined containers globally,
// untracked containers of a scale set globally and against its own limit -
// so a container that became visible after its scale set's reconciliation
// (or that its tracker could not adopt) still holds capacity. A container
// is represented by the record carrying its ID, or by a container-less
// provisioning record with its runner name (an ambiguous creation), so
// tracked runners are never counted twice. Containers confirmed removed
// during the pass are not counted.
func (m *Manager) account(inv inventory) {
	unattributed, quarantined := 0, 0
	untracked := map[string]int{}
	represented := make([]map[string]bool, len(m.pools))
	pendingNames := make([]map[string]bool, len(m.pools))
	for i, c := range m.pools {
		represented[i] = map[string]bool{}
		pendingNames[i] = map[string]bool{}
		for name, r := range c.tracker.All() {
			switch {
			case r.ContainerID != "":
				represented[i][r.ContainerID] = true
			case r.Phase == reconcile.PhaseProvisioning:
				pendingNames[i][name] = true
			}
		}
	}
	seen := map[string]bool{}
	for _, q := range inv.quarantined {
		if m.removed[q.summary.ID] {
			continue
		}
		quarantined++
		unattributed++
		seen[q.summary.ID] = true
		if !m.quarantineSeen[q.summary.ID] {
			m.logger.Error("container quarantined: ownership cannot be verified; it holds global capacity, is never removed or adopted automatically, and blocks provisioning of the scale set it claims (see docs/operations.md \"Quarantined containers\")",
				slog.String("container", shortID(q.summary.ID)),
				slog.String("runner", q.summary.Labels[docker.LabelRunner]),
				slog.String("scale_set_label", q.summary.Labels[docker.LabelLocalID]),
				slog.String("reason", q.reason))
		}
	}
	m.quarantineSeen = seen
	for i, c := range m.pools {
		for _, s := range inv.perPool[i] {
			if m.removed[s.ID] || represented[i][s.ID] || pendingNames[i][s.Labels[docker.LabelRunner]] {
				continue
			}
			untracked[c.ss.ID]++
			unattributed++
		}
	}
	if quarantined > 0 {
		m.logger.Warn("quarantined containers hold global capacity", slog.Int("quarantined", quarantined))
	}
	m.unattributed, m.quarantined, m.untracked = unattributed, quarantined, untracked
}

// refreshAccounting takes a fresh inventory and restores accounting from it
// without reconciling (no destructive action). It runs before provisioning
// in passes that did not take an inventory themselves.
func (m *Manager) refreshAccounting(ctx context.Context) error {
	inv, err := m.takeInventory(ctx)
	if err != nil {
		return err
	}
	m.account(inv)
	return nil
}

// poolState returns the scheduler's view of one scale set. Demand is known
// only from statistics of the scale set's CURRENT session (see setSession);
// stale demand never drives provisioning, retirement or probes.
func (m *Manager) poolState(c *Controller) reconcile.PoolState {
	counts := c.tracker.CountByPhase()
	stats := c.statistics()
	backingOff, failures, backoff := c.inBackoff()
	c.mu.Lock()
	resolved := c.scaleSetID != 0
	sessionDown := c.sessionDown
	advertised := c.advertised
	c.mu.Unlock()
	polling, polled, polls := c.pollState()
	shutdown := m.ShutdownRequested()
	untracked := m.untracked[c.ss.ID]
	physical := c.tracker.Physical() + untracked
	// A scale set with quarantined containers claiming it cannot provision,
	// so it admits nothing beyond its existing runners either.
	advertisable := resolved && !sessionDown && !shutdown && c.quarantined == 0
	ps := reconcile.PoolState{
		ID:                        c.ss.ID,
		MaxRunners:                c.ss.MaxRunners,
		MinIdleRunners:            c.ss.MinIdleRunners,
		MaxConcurrentProvisioning: c.ss.MaxConcurrentProvisioning,
		Physical:                  physical,
		InFlight:                  c.tracker.InFlight(),
		// Untracked containers are counted but cannot serve a job.
		Serving:     physical - untracked - c.tracker.CleaningWithContainer(),
		Idle:        counts[reconcile.PhaseIdle],
		DemandKnown: stats != nil,
		Eligible: resolved && stats != nil && !sessionDown && !backingOff && !shutdown &&
			m.inventoryValid() && m.stateHealthy() && c.quarantined == 0,
		Advertisable:  advertisable,
		Polling:       polling,
		Polled:        polled,
		Advertised:    advertised,
		ProbeEligible: advertisable && stats != nil && !backingOff,
		ProbeHeld:     m.leases.Held(c.ss.ID, polls, time.Now().UnixNano(), int64(probeLeaseMax)),
	}
	if stats != nil {
		ps.Assigned = stats.TotalAssignedJobs
		ps.Waiting = stats.TotalAvailableJobs > 0
	}
	if backingOff && ps.DemandKnown && c.policyDesired(ps.Assigned) > physical {
		c.logger.Warn("provisioning backing off after consecutive failures",
			slog.Int("consecutive_failures", failures),
			slog.String("retry_in", backoff.String()))
	}
	return ps
}

// limits returns the global limits for a pass.
func (m *Manager) limits() reconcile.GlobalLimits {
	return reconcile.GlobalLimits{
		MaxRunners:                m.cfg.Global.MaxRunners,
		MaxConcurrentProvisioning: m.cfg.Global.MaxConcurrentProvisioning,
		// Untracked containers are already part of their scale set's
		// Physical; only quarantined ones are global-only.
		Unattributed:  m.quarantined,
		MaxProbeSlots: m.cfg.Global.MaxProbeSlots,
		// Admission beyond existing runners requires complete accounting
		// and the ability to provision (durable intents).
		Blocked: !m.inventoryValid() || !m.stateHealthy(),
	}
}

func (m *Manager) poolStates() []reconcile.PoolState {
	states := make([]reconcile.PoolState, len(m.pools))
	for i, c := range m.pools {
		states[i] = m.poolState(c)
	}
	return states
}

// schedule runs one global scheduling pass inside the event loop: it
// computes the plan (reconcile.Schedule), withdraws idle warm-pool runners
// selected to yield capacity, provisions the granted runners, updates the
// capacity every message session advertises, and persists state.
//
// Reservation is atomic across scale sets: the pass runs in the single
// event loop and every grant becomes a provisioning record (counted as
// physical) before the next decision, so concurrent listener messages can
// never reserve the same capacity twice. Global and per-scale-set limits
// are decided in the same pure computation from the same snapshot.
//
// Job admission is atomic as well: listeners issue long polls concurrently
// with the loop, so the advertisement step (snapshot of poll commitments,
// plan, update of every scale set's advertisement) runs under the
// admission coordinator, which every poll commitment change also takes;
// warm-pool grants treat standing advertisements as committed because they
// are provisioned outside it.
//
// Before granting anything, a pass that did not take a Docker inventory
// itself refreshes global accounting from a fresh one; if that fails,
// nothing is provisioned (accounting would be uncertain). When persistent
// state is unhealthy, a write is attempted first and provisioning stays
// blocked unless it succeeds.
func (m *Manager) schedule(ctx context.Context) error {
	if !m.stateHealthy() {
		if err := m.store.Flush(); err == nil {
			m.setStateOK(true)
			m.logger.Info("persistent state is writable again; provisioning resumes")
		}
	}
	states := m.poolStates()
	limits := m.limits()
	plan := reconcile.ScheduleRotating(states, limits, m.cursor, m.probeCursor)
	if sumInts(plan.Grants) > 0 && !m.inventoryCurrent {
		if err := m.refreshAccounting(ctx); err != nil {
			m.logger.Warn("Docker inventory failed before provisioning; nothing is provisioned until it succeeds",
				slog.String("error", m.registry.RedactError(err).Error()))
		}
		states = m.poolStates()
		limits = m.limits()
		plan = reconcile.ScheduleRotating(states, limits, m.cursor, m.probeCursor)
	}
	m.cursor = plan.Cursor
	if plan.OverCapacity > 0 {
		m.logger.Warn("physical runners exceed the global limit (reduced configuration or unattributed containers); provisioning and new admission are paused and idle warm-pool runners are withdrawn; running jobs are preserved",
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
		m.setSchedulerOK(m.inventoryValid() && m.quarantined == 0)
	}

	// Advertise from the state after this pass (grants that failed are not
	// counted). Snapshot, plan and update are one atomic step with respect
	// to every poll commitment change (admissionCoordinator): no listener
	// can start a poll with an advertisement this step replaces, so the
	// capacity it moves between scale sets is never committed twice. Only
	// in-memory work happens while the coordinator is held.
	m.admission.lock()
	states = m.poolStates()
	if m.admission.planned != nil {
		m.admission.planned()
	}
	adv := reconcile.AdvertiseRotating(states, m.limits(), m.cursor, m.probeCursor)
	m.probeCursor = adv.ProbeCursor
	ids := make([]string, len(m.pools))
	polls := make([]uint64, len(m.pools))
	for i, c := range m.pools {
		ids[i] = c.ss.ID
		_, _, polls[i] = c.pollState()
		c.setAdvertisedLocked(adv.Advertise[i])
	}
	m.leases.Update(ids, adv.Probes, polls, time.Now().UnixNano())
	m.admission.unlock()
	if adv.Admission.Excess > 0 {
		m.logger.Warn("job admission commitments exceed free capacity plus the probe budget (capacity was consumed after a long poll was issued, or the limit was reduced); nothing new is admitted until outstanding polls return",
			slog.Int("committed", adv.Admission.Committed),
			slog.Int("budget", adv.Admission.Budget),
			slog.Int("excess", adv.Admission.Excess))
	}
	m.updateMetrics(states, adv, plan, grants, yields)

	if err := m.store.Flush(); err != nil {
		m.stateWriteFailed(err)
		if failure == nil {
			failure = fmt.Errorf("failed to persist state: %w", err)
		}
	} else {
		m.setStateOK(true)
	}
	return failure
}

func sumInts(v []int) int {
	t := 0
	for _, x := range v {
		t += x
	}
	return t
}

func (m *Manager) updateMetrics(states []reconcile.PoolState, adv reconcile.AdvertiseResult, plan reconcile.Plan, grants, yields int) {
	if m.metrics == nil {
		return
	}
	g := telemetry.GlobalSnapshot{
		MaxRunners: m.cfg.Global.MaxRunners, Unattributed: m.unattributed, Quarantined: m.quarantined,
		ScaleSets: len(m.pools), InventoryValid: m.inventoryValid(), StateHealthy: m.stateHealthy(),
		Advertised: adv.Admission.Advertised, OutstandingPolls: adv.Admission.Outstanding,
		AssignedUnservedJobs: adv.Admission.AssignedUnserved, AdmissionCommitted: adv.Admission.Committed,
		AdmissionBudget: adv.Admission.Budget, AdmissionExcess: adv.Admission.Excess,
		ProbeSlots: adv.Admission.Probes, ProbeSlotsMax: m.cfg.Global.MaxProbeSlots,
	}
	// Untracked containers are already in the scale sets' Physical.
	g.Physical = m.unattributed - sumMap(m.untracked)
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
		polling, polled, _ := c.pollState()
		outstanding := 0
		if polling {
			outstanding = polled
		}
		c.metrics.Set(telemetry.ScaleSetSnapshot{
			MaxRunners:             c.ss.MaxRunners,
			Desired:                d,
			Physical:               states[i].Physical,
			Phases:                 phases,
			AssignedJobs:           states[i].Assigned,
			Advertised:             adv.Advertise[i],
			SessionHealthy:         h.Session,
			Resolved:               h.Resolved,
			PendingDeregistrations: len(c.pendingDeregister),
			DemandKnown:            states[i].DemandKnown,
			Probe:                  adv.Probes[i],
			OutstandingPoll:        outstanding,
			AssignedUnservedJobs:   max(states[i].Assigned-states[i].Serving, 0),
			Quarantined:            c.quarantined,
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

func sumMap(v map[string]int) int {
	t := 0
	for _, x := range v {
		t += x
	}
	return t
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
//   - every managed container must be attributable to exactly one
//     configured scale set with a complete ownership identity (verified
//     against the remote identity recorded in state; containers of a scale
//     set without a recorded remote identity are tracked as unverified and
//     never removed until it is resolved);
//   - then each scale set reconciles its state against its share of the
//     SAME inventory, and global physical accounting is restored from it
//     before the first provisioning decision.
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

	// Ownership is verified against the remote identity recorded by the
	// previous run (the remote scale sets are resolved only later, by the
	// session supervisors): containers matching it are owned; containers of
	// a scale set without a recorded remote identity are tracked and counted
	// but unverified (never removed) until it is resolved.
	for _, c := range m.pools {
		if sp, ok := c.provision.(interface{ SetExpectedScaleSetID(int) }); ok {
			sp.SetExpectedScaleSetID(recorded[c.ss.ID])
		}
	}
	inv := m.attribute(all)
	for _, q := range inv.quarantined {
		problems = append(problems, fmt.Sprintf("container %s (runner %q) cannot be attributed: %s",
			shortID(q.summary.ID), q.summary.Labels[docker.LabelRunner], q.reason))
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
	m.removed = map[string]bool{}
	for i, c := range m.pools {
		c.startPass()
		if err := c.recover(ctx, inv.perPool[i]); err != nil {
			return fmt.Errorf("scale set %q: %w", c.ss.ID, err)
		}
	}
	m.setInventoryOK(true)
	m.account(inv)
	if err := m.store.Flush(); err != nil {
		m.stateWriteFailed(err)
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
	owns := c.tracker.Physical() > 0 || len(c.pendingDeregister) > 0
	if sec.RemoteID != 0 && sec.RemoteID != rs.ID && owns {
		// The configured scale set now has another ID: the recorded one was
		// replaced. Its leftover identities are deregistered against it
		// (GitHub verifies each runner belongs to it) so the scale set can
		// drain; after a restart nothing else would record it.
		if c.invalidatedID == 0 {
			c.mu.Lock()
			c.invalidatedID = sec.RemoteID
			c.mu.Unlock()
		}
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
		if l := s.Labels[docker.LabelScaleSet]; l != want {
			return fmt.Errorf("container %s (runner %q) is labelled for remote scale set %q, but %q resolved to %d; refusing to adopt it",
				shortID(s.ID), s.Labels[docker.LabelRunner], l, c.ss.Name, rs.ID)
		}
		if n := s.Labels[docker.LabelScaleSetName]; !strings.EqualFold(n, rs.Name) {
			return fmt.Errorf("container %s (runner %q) is labelled for remote scale set name %q, but %q resolved to %q; refusing to adopt it",
				shortID(s.ID), s.Labels[docker.LabelRunner], n, c.ss.Name, rs.Name)
		}
	}

	// The identity is an ownership binding: it must be durable before the
	// scale set acts on it (fail closed; the supervisor retries).
	c.mgr.store.SetIdentity(c.ss.ID, state.Identity{GitHubURL: c.ss.Scope.Key(), Name: c.ss.Name, RemoteID: rs.ID})
	if err := c.store.Flush(); err != nil {
		c.mgr.stateWriteFailed(err)
		return fmt.Errorf("cannot persist the remote scale set identity; not using it until it is durable: %w", c.registry.RedactError(err))
	}
	c.mgr.setStateOK(true)

	c.mu.Lock()
	c.scaleSetID = rs.ID
	c.scaleSetName = rs.Name
	c.resolveError = ""
	c.invalidatedID = 0
	c.mu.Unlock()
	if c.setSystemID != nil {
		c.setSystemID(rs.ID)
	}
	if sp, ok := c.provision.(interface{ SetScaleSetIdentity(int, string) }); ok {
		sp.SetScaleSetIdentity(rs.ID, rs.Name)
	}
	c.logger.Info("scale set ready",
		slog.Int("scale_set_id", rs.ID),
		slog.String("name", rs.Name),
		slog.String("github_url", c.ss.Scope.URL))
	return nil
}

// invalidateRemote runs inside the event loop after GitHub definitively
// reported the remote scale set id deleted or replaced. The scale set
// becomes unresolved (unhealthy, no provisioning, no admission, its demand
// and probe lease invalidated) while its physical runners stay tracked and
// counted. The supervisor then re-resolves the configured scale set; resolve
// fails closed while runners or pending deregistrations of the old identity
// remain, and an empty scale set adopts the replacement. Identities left by
// the old scale set are still deregistered against it (GitHub verifies each
// runner belongs to it).
func (c *Controller) invalidateRemote(id int) {
	c.mu.Lock()
	if c.scaleSetID != id {
		c.mu.Unlock()
		return
	}
	c.scaleSetID = 0
	c.scaleSetName = ""
	c.invalidatedID = id
	c.lastStats = nil
	c.resolveError = fmt.Sprintf("remote scale set %d no longer exists (deleted or replaced); re-resolving %q", id, c.ss.Name)
	c.mu.Unlock()
	c.logger.Error("remote scale set no longer exists; provisioning stopped for this scale set, its runners are preserved and counted, re-resolving",
		slog.Int("scale_set_id", id),
		slog.Int("physical", c.tracker.Physical()),
		slog.Int("pending_deregistrations", len(c.pendingDeregister)))
}

// expectedRemoteID is the remote scale set ID ownership is verified
// against (resolved, else recorded in state).
func (c *Controller) expectedRemoteID() int {
	if id := c.ScaleSetID(); id != 0 {
		return id
	}
	sec, _ := c.mgr.store.Section(c.ss.ID)
	return sec.RemoteID
}
