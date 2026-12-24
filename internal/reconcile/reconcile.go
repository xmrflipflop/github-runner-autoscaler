// Package reconcile implements the runner lifecycle state machine, capacity
// calculation and restart reconciliation decisions. It is deliberately free
// of Docker and GitHub SDK dependencies so the decision logic is fully unit
// testable.
package reconcile

import (
	"fmt"
	"sort"
	"time"

	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
)

// Phase is a runner lifecycle phase.
type Phase int

const (
	// PhaseProvisioning: container creation/start in progress.
	PhaseProvisioning Phase = iota
	// PhaseIdle: container running, waiting for a job.
	PhaseIdle
	// PhaseRunning: container executing a job.
	PhaseRunning
	// PhaseCleaning: removal in progress.
	PhaseCleaning
	// PhaseFailed: provisioning or execution failed terminally.
	PhaseFailed
)

func (p Phase) String() string {
	switch p {
	case PhaseProvisioning:
		return "provisioning"
	case PhaseIdle:
		return "idle"
	case PhaseRunning:
		return "running"
	case PhaseCleaning:
		return "cleaning"
	case PhaseFailed:
		return "failed"
	default:
		return "unknown"
	}
}

// Transition reports whether a lifecycle phase transition is valid.
// Runners never execute more than one job, so running->idle is invalid;
// completed runners go to cleaning, never back to idle.
func Transition(from, to Phase) error {
	allowed := map[Phase][]Phase{
		PhaseProvisioning: {PhaseIdle, PhaseFailed, PhaseCleaning},
		PhaseIdle:         {PhaseRunning, PhaseFailed, PhaseCleaning},
		PhaseRunning:      {PhaseCleaning, PhaseFailed},
		PhaseCleaning:     {PhaseFailed},
		PhaseFailed:       {PhaseCleaning},
	}
	for _, a := range allowed[from] {
		if a == to {
			return nil
		}
	}
	return fmt.Errorf("invalid lifecycle transition %s -> %s", from, to)
}

// Runner tracks one managed runner.
type Runner struct {
	Name        string
	ContainerID string
	JobID       string
	Phase       Phase
	CreatedAt   time.Time
	StartedAt   time.Time // when the container started running
}

// CapacityPolicy computes desired runner capacity from authoritative GitHub
// statistics. Counting individual job events is never used because events can
// be truncated, delayed, duplicated or redelivered.
type CapacityPolicy struct {
	MaxRunners     int
	MinIdleRunners int
}

// Desired returns the desired number of runner containers:
//
//	desired = min(max_runners, assigned_jobs + min_idle_runners)
//
// assignedJobs includes queued (assigned) and running jobs per GitHub's
// current API semantics. In-flight provisioning operations are counted so
// duplicate messages or retries cannot cause uncontrolled creation.
func (p CapacityPolicy) Desired(assignedJobs int, inFlight int) int {
	if assignedJobs < 0 {
		assignedJobs = 0
	}
	desired := assignedJobs + p.MinIdleRunners
	if desired > p.MaxRunners {
		desired = p.MaxRunners
	}
	// Never start more than the gap between current demand and what is
	// already being provisioned.
	gap := desired - inFlight
	if gap < 0 {
		gap = 0
	}
	return gap
}

// Tracker holds the in-memory runner table and enforces concurrency and
// capacity limits.
type Tracker struct {
	policy     CapacityPolicy
	runners    map[string]*Runner
	limitMode  config.ResourceLimitMode
	nextNameID int
}

// NewTracker creates an empty tracker.
func NewTracker(policy CapacityPolicy, limitMode config.ResourceLimitMode) *Tracker {
	return &Tracker{
		policy:    policy,
		runners:   make(map[string]*Runner),
		limitMode: limitMode,
	}
}

// NextRunnerName returns a new unique runner name for the scale set.
func (t *Tracker) NextRunnerName(prefix string) string {
	t.nextNameID++
	return fmt.Sprintf("%s-%08d", prefix, t.nextNameID)
}

// Add inserts a runner in the provisioning phase.
func (t *Tracker) Add(r *Runner) error {
	if _, ok := t.runners[r.Name]; ok {
		return fmt.Errorf("runner %q already tracked", r.Name)
	}
	if r.Phase != PhaseProvisioning {
		return fmt.Errorf("new runners must start in provisioning phase, got %s", r.Phase)
	}
	t.runners[r.Name] = r
	return nil
}

// Get returns a tracked runner by name.
func (t *Tracker) Get(name string) (*Runner, bool) {
	r, ok := t.runners[name]
	return r, ok
}

// Move transitions a runner, validating the phase graph.
func (t *Tracker) Move(name string, to Phase) error {
	r, ok := t.runners[name]
	if !ok {
		return fmt.Errorf("runner %q not tracked", name)
	}
	if err := Transition(r.Phase, to); err != nil {
		return err
	}
	r.Phase = to
	return nil
}

// Remove forgets a runner after its container is gone.
func (t *Tracker) Remove(name string) {
	delete(t.runners, name)
}

// CountByPhase returns the number of runners in each phase.
func (t *Tracker) CountByPhase() map[Phase]int {
	out := map[Phase]int{}
	for _, r := range t.runners {
		out[r.Phase]++
	}
	return out
}

// Total returns the number of tracked runners (all phases).
func (t *Tracker) Total() int { return len(t.runners) }

// InFlight returns the number of runners currently being provisioned.
func (t *Tracker) InFlight() int { return t.CountByPhase()[PhaseProvisioning] }

// BusyCount returns runners executing jobs.
func (t *Tracker) BusyCount() int { return t.CountByPhase()[PhaseRunning] }

// IdleCount returns idle (registered, waiting) runners.
func (t *Tracker) IdleCount() int { return t.CountByPhase()[PhaseIdle] }

// PlanScaleUp returns the runner names to provision to reach the desired
// count, respecting the hard capacity limit. The number of simultaneously
// in-flight provisioning operations is bounded by the controller's
// MAX_CONCURRENT_PROVISIONING setting (applied by the caller), not here.
func (t *Tracker) PlanScaleUp(assignedJobs int, now time.Time) []string {
	desired := t.policy.Desired(assignedJobs, t.InFlight()) + t.InFlight()
	gap := desired - t.Total()
	if gap <= 0 {
		return nil
	}
	if gap > t.policy.MaxRunners {
		gap = t.policy.MaxRunners
	}
	names := make([]string, 0, gap)
	for range gap {
		names = append(names, t.NextRunnerName("runner"))
	}
	_ = now
	return names
}

// ExpireIdle returns names of idle runners exceeding the idle timeout.
func (t *Tracker) ExpireIdle(idleTimeout time.Duration, now time.Time) []string {
	var out []string
	for _, r := range t.runners {
		if r.Phase == PhaseIdle && !r.StartedAt.IsZero() && now.Sub(r.StartedAt) > idleTimeout {
			out = append(out, r.Name)
		}
	}
	sort.Strings(out)
	return out
}

// ExpireLifetime returns names of runners exceeding the maximum lifetime.
func (t *Tracker) ExpireLifetime(maxLifetime time.Duration, now time.Time) []string {
	var out []string
	for _, r := range t.runners {
		if r.Phase == PhaseIdle || r.Phase == PhaseRunning {
			if !r.CreatedAt.IsZero() && now.Sub(r.CreatedAt) > maxLifetime {
				out = append(out, r.Name)
			}
		}
	}
	sort.Strings(out)
	return out
}

// RegistrationTimeoutExceeded returns names of runners stuck in provisioning
// beyond the registration timeout.
func (t *Tracker) RegistrationTimeoutExceeded(timeout time.Duration, now time.Time) []string {
	var out []string
	for _, r := range t.runners {
		if r.Phase == PhaseProvisioning && !r.CreatedAt.IsZero() && now.Sub(r.CreatedAt) > timeout {
			out = append(out, r.Name)
		}
	}
	sort.Strings(out)
	return out
}

// Recover adopts a discovered container from a previous controller
// incarnation. It is idempotent: re-adopting an already-tracked runner is a
// no-op.
func (t *Tracker) Recover(name, containerID string, phase Phase, startedAt time.Time) error {
	if r, ok := t.runners[name]; ok {
		if r.ContainerID == containerID {
			return nil // already tracked, duplicate message or restart
		}
		return fmt.Errorf("runner %q tracked with container %s, discovered %s", name, r.ContainerID, containerID)
	}
	r := &Runner{
		Name:        name,
		ContainerID: containerID,
		Phase:       phase,
		StartedAt:   startedAt,
		CreatedAt:   startedAt,
	}
	t.runners[name] = r
	return nil
}
