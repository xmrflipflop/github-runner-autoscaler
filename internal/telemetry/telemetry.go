// Package telemetry provides optional Prometheus-compatible metrics for the
// controller, using only the standard library. Metrics are disabled by
// default and, when enabled, must be bound to a loopback or firewalled
// address by deployment policy. The registry never contains secrets or
// unbounded labels: the only label is scale_set, whose values are the
// configured local scale set IDs (validated, bounded by the configuration),
// plus fixed enumerations (phase). Runner names, job IDs and tokens never
// appear.
package telemetry

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Namespace prefix for all metrics.
const Namespace = "github_runner_autoscaler"

// Metrics counts controller state and errors, globally and per scale set.
type Metrics struct {
	mu sync.Mutex

	// Global totals (names kept from the single-scale-set release).
	desiredRunners   int
	idleRunners      int
	runningRunners   int
	provisioningRun  int
	failedStarts     int
	completedJobs    int
	provisionSeconds float64

	reconcileFailures  int
	githubAPIFailures  int
	dockerAPIFailures  int
	lastReconciliation int64 // unix seconds

	// Global capacity and scheduler.
	global    GlobalSnapshot
	scheduler struct {
		passes, grants, yields, failures, blocked int
	}

	stateWriteFailures int
	eventLoop          map[string]*histogram // by operation kind (fixed set)
	eventLoopWait      histogram
	eventLoopBacklog   int
	eventLoopMax       map[string]float64 // longest operation per kind, seconds

	scaleSets map[string]*ScaleSetMetrics
}

// eventLoopBuckets are the histogram buckets (seconds) of event-loop
// operation durations and queue waits.
var eventLoopBuckets = []float64{0.01, 0.05, 0.1, 0.5, 1, 5, 15, 30, 60, 120}

// histogram is a fixed-bucket cumulative histogram.
type histogram struct {
	counts []int // per bucket, non-cumulative; last is +Inf
	sum    float64
	count  int
}

func (h *histogram) observe(v float64) {
	if h.counts == nil {
		h.counts = make([]int, len(eventLoopBuckets)+1)
	}
	i := len(eventLoopBuckets)
	for k, b := range eventLoopBuckets {
		if v <= b {
			i = k
			break
		}
	}
	h.counts[i]++
	h.sum += v
	h.count++
}

// GlobalSnapshot is the global capacity view after a scheduling pass.
type GlobalSnapshot struct {
	MaxRunners       int // configured global maximum
	Physical         int // runners that exist or may exist (all scale sets)
	Available        int // MaxRunners - Physical (negative when over capacity)
	Reservations     int // unresolved provisioning operations
	PendingDemand    int // assigned jobs not yet served by a runner
	ActiveJobs       int // runners executing jobs
	OverCapacity     int // physical runners beyond MaxRunners
	Unattributed     int // containers no tracker record represents (quarantined + untracked)
	Quarantined      int // containers whose ownership cannot be verified
	InventoryValid   bool
	StateHealthy     bool
	ScaleSetsHealthy int
	ScaleSets        int

	// Job admission (see reconcile.Admission).
	Advertised       int // sum of advertised capacities
	OutstandingPolls int // sum of capacities of outstanding long polls
	// AssignedUnservedJobs counts jobs GitHub counts as assigned
	// (TotalAssignedJobs) beyond the runners that exist or are being
	// created for them. GitHub counts a job as assigned before it is
	// acquired, so these are not necessarily acquired.
	AssignedUnservedJobs int
	AdmissionCommitted   int // max(outstanding poll, advertisement) beyond base
	AdmissionBudget      int // free capacity + probe budget
	AdmissionExcess      int
	ProbeSlots           int // probes advertised
	ProbeSlotsMax        int // configured budget
}

// New returns empty metrics.
func New() *Metrics {
	return &Metrics{
		scaleSets:    map[string]*ScaleSetMetrics{},
		eventLoop:    map[string]*histogram{},
		eventLoopMax: map[string]float64{},
	}
}

// Global returns the latest global snapshot (used by tests and the E2E
// harness to record evidence).
func (m *Metrics) Global() GlobalSnapshot {
	if m == nil {
		return GlobalSnapshot{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.global
}

// Event-loop operation kinds (the only values of the kind label).
const (
	OpMessage = "message"
	OpTick    = "tick"
	OpControl = "control"
)

// ObserveEventLoop records one event-loop operation: how long it waited
// for the loop and how long it ran.
func (m *Metrics) ObserveEventLoop(kind string, wait, run time.Duration) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.eventLoop[kind]
	if !ok {
		h = &histogram{}
		m.eventLoop[kind] = h
	}
	h.observe(run.Seconds())
	m.eventLoopWait.observe(wait.Seconds())
	if run.Seconds() > m.eventLoopMax[kind] {
		m.eventLoopMax[kind] = run.Seconds()
	}
}

// EventLoopMax returns the longest recorded operation of a kind (seconds).
func (m *Metrics) EventLoopMax(kind string) float64 {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.eventLoopMax[kind]
}

// SetEventLoopBacklog records the number of operations waiting for the
// event loop.
func (m *Metrics) SetEventLoopBacklog(n int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.eventLoopBacklog = n
}

// IncStateWriteFailure records a failed persistent state write.
func (m *Metrics) IncStateWriteFailure() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stateWriteFailures++
}

// SetGauges updates the global capacity gauges kept from the
// single-scale-set release (totals across scale sets).
func (m *Metrics) SetGauges(desired, idle, running, provisioning int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.desiredRunners = desired
	m.idleRunners = idle
	m.runningRunners = running
	m.provisioningRun = provisioning
}

// SetGlobal records the global capacity view.
func (m *Metrics) SetGlobal(g GlobalSnapshot) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.global = g
}

// RecordSchedulerPass records one scheduling pass: grants made, idle
// runners selected for withdrawal, and job demand blocked by global
// capacity.
func (m *Metrics) RecordSchedulerPass(grants, yields, blocked int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scheduler.passes++
	m.scheduler.grants += grants
	m.scheduler.yields += yields
	m.scheduler.blocked = blocked
}

// IncSchedulerFailure records a scheduling pass that could not complete
// (for example a provisioning intent that could not be persisted).
func (m *Metrics) IncSchedulerFailure() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scheduler.failures++
}

// AddProvisionLatency adds a provision latency sample in seconds.
func (m *Metrics) AddProvisionLatency(seconds float64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.provisionSeconds += seconds
}

// IncFailedStart records a failed runner start.
func (m *Metrics) IncFailedStart() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failedStarts++
}

// IncCompletedJob records a completed job.
func (m *Metrics) IncCompletedJob() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.completedJobs++
}

// IncReconcileFailure records a reconciliation failure.
func (m *Metrics) IncReconcileFailure() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reconcileFailures++
}

// IncGitHubFailure records a GitHub API failure.
func (m *Metrics) IncGitHubFailure() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.githubAPIFailures++
}

// IncDockerFailure records a Docker API failure.
func (m *Metrics) IncDockerFailure() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dockerAPIFailures++
}

// SetReconciled records the last successful reconciliation time.
func (m *Metrics) SetReconciled(t time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastReconciliation = t.Unix()
}

// ScaleSet returns (registering) the metrics of one scale set. id must be a
// configured local scale set ID. A nil Metrics returns nil, whose methods
// are no-ops.
func (m *Metrics) ScaleSet(id string) *ScaleSetMetrics {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.scaleSets[id]; ok {
		return s
	}
	s := &ScaleSetMetrics{id: id, parent: m}
	m.scaleSets[id] = s
	return s
}

// ScaleSetMetrics are the metrics of one scale set. Counters also feed the
// global totals.
type ScaleSetMetrics struct {
	id     string
	parent *Metrics

	// guarded by parent.mu
	snap                 ScaleSetSnapshot
	provisioningFailures int
	cleanupFailures      int
	githubFailures       int
	reconcileFailures    int
	completedJobs        int
	declinedOffers       int
	lateCreations        int
	lastReconciliation   int64
}

// AddDeclinedOffers records job offers declined by the admission check.
func (s *ScaleSetMetrics) AddDeclinedOffers(n int) {
	if s == nil {
		return
	}
	s.parent.mu.Lock()
	defer s.parent.mu.Unlock()
	s.declinedOffers += n
}

// IncLateCreation records a container of an ambiguous creation that
// appeared after its capacity reservation had been released.
func (s *ScaleSetMetrics) IncLateCreation() {
	if s == nil {
		return
	}
	s.parent.mu.Lock()
	defer s.parent.mu.Unlock()
	s.lateCreations++
}

// LateCreations returns the number of late creations (tests).
func (s *ScaleSetMetrics) LateCreations() int {
	if s == nil {
		return 0
	}
	s.parent.mu.Lock()
	defer s.parent.mu.Unlock()
	return s.lateCreations
}

// ScaleSetSnapshot is the gauge view of one scale set.
type ScaleSetSnapshot struct {
	MaxRunners             int
	Desired                int
	Physical               int
	Phases                 map[string]int // running, idle, provisioning, unknown, cleaning
	AssignedJobs           int
	Advertised             int
	SessionHealthy         bool
	Resolved               bool
	PendingDeregistrations int
	DemandKnown            bool
	Probe                  bool
	OutstandingPoll        int // capacity of the outstanding long poll (0 if none)
	AssignedUnservedJobs   int // assigned (not necessarily acquired) jobs beyond serving runners
	Quarantined            int
}

// Set records the scale set's gauges.
func (s *ScaleSetMetrics) Set(snap ScaleSetSnapshot) {
	if s == nil {
		return
	}
	s.parent.mu.Lock()
	defer s.parent.mu.Unlock()
	s.snap = snap
}

// IncFailedStart records a failed runner start of the scale set.
func (s *ScaleSetMetrics) IncFailedStart() {
	if s == nil {
		return
	}
	s.parent.mu.Lock()
	s.provisioningFailures++
	s.parent.mu.Unlock()
	s.parent.IncFailedStart()
}

// IncCleanupFailure records a failed container removal of the scale set.
func (s *ScaleSetMetrics) IncCleanupFailure() {
	if s == nil {
		return
	}
	s.parent.mu.Lock()
	s.cleanupFailures++
	s.parent.mu.Unlock()
	s.parent.IncDockerFailure()
}

// IncGitHubFailure records a GitHub API failure of the scale set.
func (s *ScaleSetMetrics) IncGitHubFailure() {
	if s == nil {
		return
	}
	s.parent.mu.Lock()
	s.githubFailures++
	s.parent.mu.Unlock()
	s.parent.IncGitHubFailure()
}

// IncReconcileFailure records a reconciliation failure of the scale set.
func (s *ScaleSetMetrics) IncReconcileFailure() {
	if s == nil {
		return
	}
	s.parent.mu.Lock()
	s.reconcileFailures++
	s.parent.mu.Unlock()
	s.parent.IncReconcileFailure()
}

// IncCompletedJob records a completed job of the scale set.
func (s *ScaleSetMetrics) IncCompletedJob() {
	if s == nil {
		return
	}
	s.parent.mu.Lock()
	s.completedJobs++
	s.parent.mu.Unlock()
	s.parent.IncCompletedJob()
}

// AddProvisionLatency adds a provision latency sample in seconds.
func (s *ScaleSetMetrics) AddProvisionLatency(seconds float64) {
	if s == nil {
		return
	}
	s.parent.AddProvisionLatency(seconds)
}

// SetReconciled records the scale set's last successful reconciliation.
func (s *ScaleSetMetrics) SetReconciled(t time.Time) {
	if s == nil {
		return
	}
	s.parent.mu.Lock()
	s.lastReconciliation = t.Unix()
	s.parent.mu.Unlock()
	s.parent.SetReconciled(t)
}

// sample is one rendered metric line.
type sample struct {
	name, kind, labels string
	value              float64
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// Render returns the metrics in Prometheus text exposition format.
func (m *Metrics) Render() string {
	m.mu.Lock()
	defer m.mu.Unlock()

	var out []sample
	add := func(name, kind, labels string, v float64) {
		out = append(out, sample{name: name, kind: kind, labels: labels, value: v})
	}
	// Single-scale-set era names, now totals across scale sets.
	add("desired_runners", "gauge", "", float64(m.desiredRunners))
	add("idle_runners", "gauge", "", float64(m.idleRunners))
	add("running_runners", "gauge", "", float64(m.runningRunners))
	add("runners_provisioning", "gauge", "", float64(m.provisioningRun))
	add("runner_start_failures_total", "gauge", "", float64(m.failedStarts))
	add("jobs_completed_total", "gauge", "", float64(m.completedJobs))
	add("provision_latency_seconds_sum", "gauge", "", m.provisionSeconds)
	add("reconciliation_failures_total", "gauge", "", float64(m.reconcileFailures))
	add("github_api_failures_total", "gauge", "", float64(m.githubAPIFailures))
	add("docker_api_failures_total", "gauge", "", float64(m.dockerAPIFailures))
	if m.lastReconciliation > 0 {
		add("last_successful_reconciliation_unixtime", "gauge", "", float64(m.lastReconciliation))
	}

	g := m.global
	add("global_max_runners", "gauge", "", float64(g.MaxRunners))
	add("global_physical_runners", "gauge", "", float64(g.Physical))
	add("global_available_capacity", "gauge", "", float64(g.Available))
	add("global_provisioning_reservations", "gauge", "", float64(g.Reservations))
	add("global_pending_job_demand", "gauge", "", float64(g.PendingDemand))
	add("global_active_jobs", "gauge", "", float64(g.ActiveJobs))
	add("global_over_capacity_runners", "gauge", "", float64(g.OverCapacity))
	add("global_unattributed_containers", "gauge", "", float64(g.Unattributed))
	add("global_quarantined_containers", "gauge", "", float64(g.Quarantined))
	add("global_inventory_valid", "gauge", "", b2f(g.InventoryValid))
	add("state_healthy", "gauge", "", b2f(g.StateHealthy))
	add("state_write_failures_total", "counter", "", float64(m.stateWriteFailures))
	add("admission_advertised_capacity", "gauge", "", float64(g.Advertised))
	add("admission_outstanding_poll_capacity", "gauge", "", float64(g.OutstandingPolls))
	add("admission_assigned_unserved_jobs", "gauge", "", float64(g.AssignedUnservedJobs))
	add("admission_committed", "gauge", "", float64(g.AdmissionCommitted))
	add("admission_budget", "gauge", "", float64(g.AdmissionBudget))
	add("admission_excess", "gauge", "", float64(g.AdmissionExcess))
	add("admission_probe_slots", "gauge", "", float64(g.ProbeSlots))
	add("admission_probe_slots_max", "gauge", "", float64(g.ProbeSlotsMax))
	add("event_loop_backlog", "gauge", "", float64(m.eventLoopBacklog))
	renderHistogram := func(name, labels string, h *histogram) {
		if h.counts == nil {
			h.counts = make([]int, len(eventLoopBuckets)+1)
		}
		cum := 0
		sep := ""
		if labels != "" {
			sep = ","
		}
		for i, b := range eventLoopBuckets {
			cum += h.counts[i]
			add(name+"_bucket", "histogram", labels+sep+fmt.Sprintf(`le="%g"`, b), float64(cum))
		}
		cum += h.counts[len(eventLoopBuckets)]
		add(name+"_bucket", "histogram", labels+sep+`le="+Inf"`, float64(cum))
		add(name+"_sum", "histogram", labels, h.sum)
		add(name+"_count", "histogram", labels, float64(h.count))
	}
	kinds := make([]string, 0, len(m.eventLoop))
	for k := range m.eventLoop {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		renderHistogram("event_loop_operation_seconds", fmt.Sprintf(`kind="%s"`, escapeLabel(k)), m.eventLoop[k])
	}
	renderHistogram("event_loop_queue_wait_seconds", "", &m.eventLoopWait)
	add("scale_sets_configured", "gauge", "", float64(g.ScaleSets))
	add("scale_sets_healthy", "gauge", "", float64(g.ScaleSetsHealthy))
	add("scheduler_passes_total", "counter", "", float64(m.scheduler.passes))
	add("scheduler_grants_total", "counter", "", float64(m.scheduler.grants))
	add("scheduler_yields_total", "counter", "", float64(m.scheduler.yields))
	add("scheduler_failures_total", "counter", "", float64(m.scheduler.failures))
	add("scheduler_blocked_job_demand", "gauge", "", float64(m.scheduler.blocked))

	ids := make([]string, 0, len(m.scaleSets))
	for id := range m.scaleSets {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		s := m.scaleSets[id]
		l := fmt.Sprintf(`scale_set="%s"`, escapeLabel(id))
		add("scale_set_max_runners", "gauge", l, float64(s.snap.MaxRunners))
		add("scale_set_desired_runners", "gauge", l, float64(s.snap.Desired))
		add("scale_set_physical_runners", "gauge", l, float64(s.snap.Physical))
		for _, phase := range []string{"cleaning", "idle", "provisioning", "running", "unknown"} {
			add("scale_set_runners", "gauge", l+fmt.Sprintf(`,phase="%s"`, phase), float64(s.snap.Phases[phase]))
		}
		add("scale_set_assigned_jobs", "gauge", l, float64(s.snap.AssignedJobs))
		add("scale_set_advertised_capacity", "gauge", l, float64(s.snap.Advertised))
		add("scale_set_github_session_healthy", "gauge", l, b2f(s.snap.SessionHealthy))
		add("scale_set_resolved", "gauge", l, b2f(s.snap.Resolved))
		add("scale_set_pending_deregistrations", "gauge", l, float64(s.snap.PendingDeregistrations))
		add("scale_set_demand_known", "gauge", l, b2f(s.snap.DemandKnown))
		add("scale_set_probe", "gauge", l, b2f(s.snap.Probe))
		add("scale_set_outstanding_poll_capacity", "gauge", l, float64(s.snap.OutstandingPoll))
		add("scale_set_assigned_unserved_jobs", "gauge", l, float64(s.snap.AssignedUnservedJobs))
		add("scale_set_quarantined_containers", "gauge", l, float64(s.snap.Quarantined))
		add("scale_set_declined_job_offers_total", "counter", l, float64(s.declinedOffers))
		add("scale_set_late_creations_total", "counter", l, float64(s.lateCreations))
		add("scale_set_provisioning_failures_total", "counter", l, float64(s.provisioningFailures))
		add("scale_set_cleanup_failures_total", "counter", l, float64(s.cleanupFailures))
		add("scale_set_github_api_failures_total", "counter", l, float64(s.githubFailures))
		add("scale_set_reconciliation_failures_total", "counter", l, float64(s.reconcileFailures))
		add("scale_set_jobs_completed_total", "counter", l, float64(s.completedJobs))
		if s.lastReconciliation > 0 {
			add("scale_set_last_successful_reconciliation_unixtime", "gauge", l, float64(s.lastReconciliation))
		}
	}

	// Group samples by metric name (stable order) with one TYPE line each.
	sort.SliceStable(out, func(i, j int) bool { return out[i].name < out[j].name })
	var b strings.Builder
	last := ""
	for _, s := range out {
		typeName := s.name
		if s.kind == "histogram" {
			for _, suffix := range []string{"_bucket", "_sum", "_count"} {
				typeName = strings.TrimSuffix(typeName, suffix)
			}
		}
		if typeName != last {
			fmt.Fprintf(&b, "# TYPE %s_%s %s\n", Namespace, typeName, s.kind)
			last = typeName
		}
		if s.labels != "" {
			fmt.Fprintf(&b, "%s_%s{%s} %g\n", Namespace, s.name, s.labels, s.value)
		} else {
			fmt.Fprintf(&b, "%s_%s %g\n", Namespace, s.name, s.value)
		}
	}
	return b.String()
}

func escapeLabel(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

// Handler returns an HTTP handler exposing metrics. It is the caller's
// responsibility to bind it to a non-public address; the handler itself
// performs no authentication.
func (m *Metrics) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = fmt.Fprint(w, m.Render())
	})
}
