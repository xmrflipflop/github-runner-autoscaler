// Package reconcile implements the runner lifecycle state machine, capacity
// calculation and restart reconciliation decisions. It is deliberately free
// of Docker and GitHub SDK dependencies so the decision logic is fully unit
// testable.
package reconcile

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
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
	// PhaseCleaning: removal in progress. Removal is retried until it
	// succeeds; cleanup is idempotent.
	PhaseCleaning
	// PhaseFailed: provisioning or execution failed terminally. Failed
	// runners hold no container and do not consume capacity; the record
	// is retained only for observability and is garbage-collected.
	PhaseFailed
	// PhaseUnknown: the runner's true state could not be established
	// (for example after a restart where the container's job state is
	// ambiguous). Runners in this phase are retained and never removed
	// automatically; they are only removed after GitHub confirms the
	// runner no longer exists.
	PhaseUnknown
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
	case PhaseUnknown:
		return "unknown"
	default:
		return "unknown"
	}
}

// Transition reports whether a lifecycle phase transition is valid.
// Runners never execute more than one job, so running->idle is invalid;
// completed runners go to cleaning, never back to idle.
//
// cleaning->cleaning is valid so redelivered completion messages resume an
// interrupted cleanup instead of rejecting the operation; cleanup is
// idempotent and retried until removal succeeds.
func Transition(from, to Phase) error {
	allowed := map[Phase][]Phase{
		PhaseProvisioning: {PhaseIdle, PhaseFailed, PhaseCleaning, PhaseUnknown},
		PhaseIdle:         {PhaseRunning, PhaseFailed, PhaseCleaning, PhaseUnknown},
		PhaseRunning:      {PhaseCleaning, PhaseFailed, PhaseUnknown},
		PhaseCleaning:     {PhaseFailed, PhaseCleaning},
		PhaseFailed:       {PhaseCleaning},
		PhaseUnknown:      {PhaseIdle, PhaseRunning, PhaseCleaning, PhaseFailed},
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

// Desired returns the desired total number of runner containers:
//
//	desired = min(max_runners, assigned_jobs + min_idle_runners)
//
// assignedJobs is GitHub's TotalAssignedJobs statistic, which per the SDK
// semantics already includes both queued and running jobs (running jobs are
// NOT counted separately; doing so double-counts demand). In-flight
// provisioning operations are counted so duplicate messages or retries cannot
// cause uncontrolled creation.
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

// TotalDesired returns the desired total runner count without subtracting
// in-flight provisioning, for comparisons against current capacity during
// scale-up and scale-down decisions.
func (p CapacityPolicy) TotalDesired(assignedJobs int) int {
	if assignedJobs < 0 {
		assignedJobs = 0
	}
	desired := assignedJobs + p.MinIdleRunners
	if desired > p.MaxRunners {
		desired = p.MaxRunners
	}
	return desired
}

// Tracker holds the in-memory runner table and enforces concurrency and
// capacity limits. It is safe for concurrent use: the controller's message
// handler and the periodic reconciliation loop access it from different
// goroutines.
type Tracker struct {
	mu        sync.Mutex
	policy    CapacityPolicy
	runners   map[string]*Runner
	limitMode config.ResourceLimitMode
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
// Names embed a random UUID so they stay unique across controller restarts:
// an in-memory counter would reset to the same value and could collide with
// a container or GitHub registration left behind by a previous incarnation.
func (t *Tracker) NextRunnerName(prefix string) string {
	return fmt.Sprintf("%s-%s", prefix, uuid.NewString())
}

// Add inserts a runner in the provisioning phase.
func (t *Tracker) Add(r *Runner) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.add(r)
}

func (t *Tracker) add(r *Runner) error {
	if _, ok := t.runners[r.Name]; ok {
		return fmt.Errorf("runner %q already tracked", r.Name)
	}
	if r.Phase != PhaseProvisioning {
		return fmt.Errorf("new runners must start in provisioning phase, got %s", r.Phase)
	}
	t.runners[r.Name] = r
	return nil
}

// Get returns a tracked runner by name. The returned pointer is a live
// reference; mutate it only while holding the tracker lock or through
// Tracker methods.
func (t *Tracker) Get(name string) (*Runner, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.runners[name]
	return r, ok
}

// Move transitions a runner, validating the phase graph.
func (t *Tracker) Move(name string, to Phase) error {
	t.mu.Lock()
	defer t.mu.Unlock()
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
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.runners, name)
}

// CountByPhase returns the number of runners in each phase.
func (t *Tracker) CountByPhase() map[Phase]int {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := map[Phase]int{}
	for _, r := range t.runners {
		out[r.Phase]++
	}
	return out
}

// Active returns the number of tracked runners that hold real capacity:
// containers that exist and may be serving jobs. Failed records (no
// container was ever created or it was confirmed removed) and unknown
// records (state could not be established, no container confirmed) are
// excluded so they never permanently consume runner capacity.
func (t *Tracker) Active() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active()
}

func (t *Tracker) active() int {
	n := 0
	for _, r := range t.runners {
		switch r.Phase {
		case PhaseFailed, PhaseUnknown:
		default:
			n++
		}
	}
	return n
}

// Total returns the number of tracked runners in all phases. It includes
// failed and unknown records, which hold no capacity; use Active for
// capacity accounting.
func (t *Tracker) Total() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.runners)
}

// InFlight returns the number of runners currently being provisioned.
func (t *Tracker) InFlight() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, r := range t.runners {
		if r.Phase == PhaseProvisioning {
			n++
		}
	}
	return n
}

// BusyCount returns runners executing jobs.
func (t *Tracker) BusyCount() int { return t.CountByPhase()[PhaseRunning] }

// IdleCount returns idle (registered, waiting) runners.
func (t *Tracker) IdleCount() int { return t.CountByPhase()[PhaseIdle] }

// PlanScaleUp returns the runner names to provision to reach the desired
// count, respecting the hard capacity limit. The number of simultaneously
// in-flight provisioning operations is bounded by the controller's
// MAX_CONCURRENT_PROVISIONING setting (applied by the caller), not here.
func (t *Tracker) PlanScaleUp(assignedJobs int, now time.Time) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	desired := t.policy.Desired(assignedJobs, t.inFlightLocked()) + t.inFlightLocked()
	gap := desired - t.active()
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

func (t *Tracker) inFlightLocked() int {
	n := 0
	for _, r := range t.runners {
		if r.Phase == PhaseProvisioning {
			n++
		}
	}
	return n
}

// ExpireIdle returns names of idle runners exceeding the idle timeout.
func (t *Tracker) ExpireIdle(idleTimeout time.Duration, now time.Time) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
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
	t.mu.Lock()
	defer t.mu.Unlock()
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
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []string
	for _, r := range t.runners {
		if r.Phase == PhaseProvisioning && !r.CreatedAt.IsZero() && now.Sub(r.CreatedAt) > timeout {
			out = append(out, r.Name)
		}
	}
	sort.Strings(out)
	return out
}

// ExpireFailed returns names of failed records older than the retention
// window. Failed records are kept briefly for observability and then
// dropped so the tracker cannot grow without bound. The associated
// containers were already confirmed removed before the record entered the
// failed phase.
func (t *Tracker) ExpireFailed(retention time.Duration, now time.Time) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []string
	for _, r := range t.runners {
		if r.Phase == PhaseFailed && !r.CreatedAt.IsZero() && now.Sub(r.CreatedAt) > retention {
			out = append(out, r.Name)
		}
	}
	sort.Strings(out)
	return out
}

// SurplusIdle returns names of idle runners beyond the desired count, oldest
// first, used to converge toward desired capacity while demand drops. Running
// runners are never returned: active jobs are always preserved.
func (t *Tracker) SurplusIdle(desired int) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	active := t.active()
	if active <= desired {
		return nil
	}
	surplus := active - desired
	candidates := make([]*Runner, 0, len(t.runners))
	for _, r := range t.runners {
		if r.Phase == PhaseIdle {
			candidates = append(candidates, r)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].StartedAt.Before(candidates[j].StartedAt)
	})
	out := make([]string, 0, surplus)
	for _, r := range candidates {
		if len(out) >= surplus {
			break
		}
		out = append(out, r.Name)
	}
	return out
}

// Recover adopts a discovered container from a previous controller
// incarnation. It is idempotent: re-adopting an already-tracked runner is a
// no-op. A zero startedAt means the container's start time could not be
// determined; such runners are recovered in the unknown phase and are never
// removed automatically until their state is confirmed.
func (t *Tracker) Recover(name, containerID string, phase Phase, startedAt time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r, ok := t.runners[name]; ok {
		if r.ContainerID == containerID {
			return nil // already tracked, duplicate message or restart
		}
		return fmt.Errorf("runner %q tracked with container %s, discovered %s", name, r.ContainerID, containerID)
	}
	if startedAt.IsZero() {
		phase = PhaseUnknown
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

// All returns all tracked runners keyed by name.
func (t *Tracker) All() map[string]*Runner {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]*Runner, len(t.runners))
	for name, r := range t.runners {
		out[name] = r
	}
	return out
}
