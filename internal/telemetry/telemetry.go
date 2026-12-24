// Package telemetry provides optional Prometheus-compatible metrics for the
// controller, using only the standard library. Metrics are disabled by
// default and, when enabled, must be bound to a loopback or firewalled
// address by deployment policy. The registry never contains secrets or
// unbounded labels such as runner names or job IDs.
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

// Metrics counts controller state and errors.
type Metrics struct {
	mu sync.Mutex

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
}

// New returns empty metrics.
func New() *Metrics { return &Metrics{} }

// SetGauges updates capacity gauges.
func (m *Metrics) SetGauges(desired, idle, running, provisioning int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.desiredRunners = desired
	m.idleRunners = idle
	m.runningRunners = running
	m.provisioningRun = provisioning
}

// AddProvisionLatency adds a provision latency sample in seconds.
func (m *Metrics) AddProvisionLatency(seconds float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.provisionSeconds += seconds
}

// IncFailedStart records a failed runner start.
func (m *Metrics) IncFailedStart() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failedStarts++
}

// IncCompletedJob records a completed job.
func (m *Metrics) IncCompletedJob() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.completedJobs++
}

// IncReconcileFailure records a reconciliation failure.
func (m *Metrics) IncReconcileFailure() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reconcileFailures++
}

// IncGitHubFailure records a GitHub API failure.
func (m *Metrics) IncGitHubFailure() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.githubAPIFailures++
}

// IncDockerFailure records a Docker API failure.
func (m *Metrics) IncDockerFailure() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dockerAPIFailures++
}

// SetReconciled records the last successful reconciliation time.
func (m *Metrics) SetReconciled(t time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastReconciliation = t.Unix()
}

// Render returns the metrics in Prometheus text exposition format.
func (m *Metrics) Render() string {
	m.mu.Lock()
	defer m.mu.Unlock()

	values := map[string]float64{
		"desired_runners":               float64(m.desiredRunners),
		"idle_runners":                  float64(m.idleRunners),
		"running_runners":               float64(m.runningRunners),
		"runners_provisioning":          float64(m.provisioningRun),
		"runner_start_failures_total":   float64(m.failedStarts),
		"jobs_completed_total":          float64(m.completedJobs),
		"provision_latency_seconds_sum": m.provisionSeconds,
		"reconciliation_failures_total": float64(m.reconcileFailures),
		"github_api_failures_total":     float64(m.githubAPIFailures),
		"docker_api_failures_total":     float64(m.dockerAPIFailures),
	}
	if m.lastReconciliation > 0 {
		values["last_successful_reconciliation_unixtime"] = float64(m.lastReconciliation)
	}

	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)

	var b strings.Builder
	for _, name := range names {
		fmt.Fprintf(&b, "# TYPE %s_%s gauge\n", Namespace, name)
		fmt.Fprintf(&b, "%s_%s %g\n", Namespace, name, values[name])
	}
	return b.String()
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
