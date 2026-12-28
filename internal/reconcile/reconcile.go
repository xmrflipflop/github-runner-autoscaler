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
	// PhaseFailed: provisioning failed and no container exists (none was
	// created, or its removal was confirmed). Failed runners do not consume
	// capacity; the record is retained only for observability and is
	// garbage-collected. A container discovered later for a failed record
	// is re-attached (failed -> unknown or cleaning).
	PhaseFailed
	// PhaseUnknown: the runner's true state could not be established
	// (for example after a restart where the container's job state is
	// ambiguous). Runners in this phase are retained and never removed on
	// timers or by inference from container age; only authoritative GitHub
	// job events or a confirmed container exit resolve them. An unknown
	// runner with a container consumes capacity.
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
//
// failed->unknown and failed->cleaning re-attach a container discovered for a
// record whose creation outcome was ambiguous (for example a lost Docker API
// response).
func Transition(from, to Phase) error {
	allowed := map[Phase][]Phase{
		PhaseProvisioning: {PhaseIdle, PhaseFailed, PhaseCleaning, PhaseUnknown},
		PhaseIdle:         {PhaseRunning, PhaseFailed, PhaseCleaning, PhaseUnknown},
		PhaseRunning:      {PhaseCleaning, PhaseFailed, PhaseUnknown},
		PhaseCleaning:     {PhaseFailed, PhaseCleaning},
		PhaseFailed:       {PhaseCleaning, PhaseUnknown},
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
	// Registered reports whether GitHub authoritatively confirmed the runner
	// registered (a registration lookup or a job event). Container startup
	// is NOT registration proof: unregistered runners are reaped by the
	// registration timeout.
	Registered bool
	// ExitObservedAt records when reconciliation first observed the runner's
	// container exited while the runner was tracked as running. It bounds how
	// long a missing GitHub completion event defers cleanup (see
	// ObserveExit/ExitGraceExpired). Zero means no exit was observed.
	ExitObservedAt time.Time
	// NotReadySince records when an authoritative GitHub lookup first
	// reported the runner neither connected nor busy (identity absent, or
	// present but offline). The window is CONTINUOUS: any lookup reporting
	// the runner online or busy clears it, and so does a failed lookup (an
	// unavailable API is not evidence that the runner stayed offline). Zero
	// means no such observation since the last reset.
	NotReadySince time.Time
	// LookupFailing reports that the most recent GitHub status lookup
	// failed. A runner is never removed on the strength of a stale
	// observation while lookups fail.
	LookupFailing bool
	// Completed records that GitHub reported the runner's job completed.
	// The ephemeral runner deregisters itself then, so the controller does
	// not deregister its identity.
	Completed bool
	// Deregistered records that the controller withdrew the runner's GitHub
	// identity from scheduling before removing its container, so removal
	// does not deregister it again.
	Deregistered bool
	// AmbiguousSince records when a container creation for this
	// provisioning record became ambiguous (the create call failed without
	// a definitive answer, or the intent was found unresolved after a
	// restart). AbsentObservations counts consecutive complete Docker
	// inventories since then that did not contain its container. The
	// reservation is held until both bounds are met (see the controller's
	// ambiguousCreateHold).
	AmbiguousSince     time.Time
	AbsentObservations int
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
// capacity limits. It is safe for concurrent use, and no mutable reference to
// a tracked record ever leaves the tracker: reads return copies and every
// mutation goes through a Tracker method. The controller additionally
// serialises all decisions through a single event loop.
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
	cp := *r
	t.runners[r.Name] = &cp
	return nil
}

// Get returns a snapshot of a tracked runner. Mutating the returned value
// does not affect tracked state; use the Tracker methods instead.
func (t *Tracker) Get(name string) (Runner, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.runners[name]
	if !ok {
		return Runner{}, false
	}
	return *r, true
}

// SetContainer records the container backing a runner and, when non-zero,
// its start time.
func (t *Tracker) SetContainer(name, containerID string, startedAt time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.runners[name]
	if !ok {
		return fmt.Errorf("runner %q not tracked", name)
	}
	r.ContainerID = containerID
	if !startedAt.IsZero() {
		r.StartedAt = startedAt
	}
	return nil
}

// MarkAmbiguous records that the container creation of a provisioning
// record became ambiguous at t (idempotent: the first time wins).
func (t *Tracker) MarkAmbiguous(name string, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r, ok := t.runners[name]; ok && r.AmbiguousSince.IsZero() {
		r.AmbiguousSince = at
		r.AbsentObservations = 0
	}
}

// AmbiguousSince returns when the record's creation became ambiguous; for a
// record never marked it returns its creation time (zero if unknown).
func (t *Tracker) AmbiguousSince(name string) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.runners[name]
	if !ok {
		return time.Time{}
	}
	if r.AmbiguousSince.IsZero() {
		return r.CreatedAt
	}
	return r.AmbiguousSince
}

// ObserveAbsent records one complete Docker inventory that did not contain
// the record's container and returns the consecutive count. A record never
// marked ambiguous is marked now.
func (t *Tracker) ObserveAbsent(name string, now time.Time) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.runners[name]
	if !ok {
		return 0
	}
	if r.AmbiguousSince.IsZero() {
		r.AmbiguousSince = now
	}
	r.AbsentObservations++
	return r.AbsentObservations
}

// AgeAmbiguous moves a record's ambiguity start into the past (tests).
func (t *Tracker) AgeAmbiguous(name string, d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r, ok := t.runners[name]; ok {
		if r.AmbiguousSince.IsZero() {
			r.AmbiguousSince = time.Now()
		}
		r.AmbiguousSince = r.AmbiguousSince.Add(-d)
	}
}

// MarkRunning transitions a runner to running and records the job it
// executes, atomically. A job event is authoritative registration evidence
// (GitHub cannot start a job on a runner it does not know), so the runner is
// marked registered. A runner still in the provisioning phase (its container
// started but registration was never confirmed) is first resolved through
// the unknown phase: the event proves GitHub knows the runner, but the
// pre-registration phase was ambiguous, so unknown is the safe intermediate.
func (t *Tracker) MarkRunning(name, jobID string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.runners[name]
	if !ok {
		return fmt.Errorf("runner %q not tracked", name)
	}
	if r.Phase == PhaseRunning {
		// Idempotent: GitHub reported the runner busy before its (delayed)
		// job started event arrived, or the event was redelivered. Record the
		// job ID if it was not known yet.
		if r.JobID == "" {
			r.JobID = jobID
		}
		r.Registered = true
		return nil
	}
	if r.Phase == PhaseProvisioning && !r.Registered {
		if err := Transition(r.Phase, PhaseUnknown); err != nil {
			return err
		}
		r.Phase = PhaseUnknown
	}
	if err := Transition(r.Phase, PhaseRunning); err != nil {
		return err
	}
	r.Phase = PhaseRunning
	r.JobID = jobID
	r.Registered = true
	return nil
}

// MarkRegistered records that GitHub authoritatively confirmed the runner
// registered. It is idempotent.
func (t *Tracker) MarkRegistered(name string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.runners[name]
	if !ok {
		return fmt.Errorf("runner %q not tracked", name)
	}
	r.Registered = true
	return nil
}

// RecordLookup records the outcome of an authoritative GitHub status lookup
// for a runner. A failed lookup marks LookupFailing AND resets the
// NotReadySince window: API unavailability is not proof that the runner
// stayed disconnected, so the not-ready window must restart from the next
// successful authoritative observation. Successful lookups clear
// LookupFailing and either start/continue (notReady) or clear the window.
func (t *Tracker) RecordLookup(name string, notReady, failed bool, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.runners[name]
	if !ok {
		return
	}
	if failed {
		r.LookupFailing = true
		r.NotReadySince = time.Time{}
		return
	}
	r.LookupFailing = false
	switch {
	case !notReady:
		r.NotReadySince = time.Time{}
	case r.NotReadySince.IsZero():
		r.NotReadySince = now
	}
}

// NotReadyExpired returns runners that GitHub has authoritatively and
// continuously reported as not connected and not busy for longer than
// timeout: unconfirmed provisioning runners and unknown runners that hold a
// container. Runners whose latest lookup failed are excluded (a failed lookup
// also restarts the window), so uncertainty alone never removes a runner.
// Idle and running runners are excluded: their state was confirmed by
// GitHub. Callers must still obtain a fresh authoritative observation
// before acting on the result.
func (t *Tracker) NotReadyExpired(timeout time.Duration, now time.Time) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []string
	for _, r := range t.runners {
		if r.ContainerID == "" || r.LookupFailing || r.NotReadySince.IsZero() {
			continue
		}
		unconfirmed := r.Phase == PhaseProvisioning && !r.Registered
		if !unconfirmed && r.Phase != PhaseUnknown {
			continue
		}
		if now.Sub(r.NotReadySince) > timeout {
			out = append(out, r.Name)
		}
	}
	sort.Strings(out)
	return out
}

// AgeNotReady ages a runner's NotReadySince observation back by d (see
// AgeStart for why this exists). It is a no-op without an observation.
func (t *Tracker) AgeNotReady(name string, d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r, ok := t.runners[name]; ok && !r.NotReadySince.IsZero() {
		r.NotReadySince = r.NotReadySince.Add(-d)
	}
}

// MarkDeregistered records that the runner's GitHub identity was withdrawn
// (deregistered) before its container is removed.
func (t *Tracker) MarkDeregistered(name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r, ok := t.runners[name]; ok {
		r.Deregistered = true
	}
}

// MarkCompleted records that GitHub reported the runner's job completed.
func (t *Tracker) MarkCompleted(name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r, ok := t.runners[name]; ok {
		r.Completed = true
	}
}

// ObserveExit records that reconciliation saw the runner's container in a
// non-running state while the runner was tracked as running. The first
// observation stamps ExitObservedAt; later observations keep the original
// stamp so the grace deadline cannot be extended. It reports whether the
// bounded grace has expired and the runner must be cleaned up even though
// no GitHub completion event arrived. Runners not tracked as running are
// never stamped here (other phases resolve exits through their own paths).
func (t *Tracker) ObserveExit(name string, now time.Time) (firstObserved bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.runners[name]
	if !ok || r.Phase != PhaseRunning {
		return false
	}
	if r.ExitObservedAt.IsZero() {
		r.ExitObservedAt = now
		return true
	}
	return false
}

// ExitGraceExpired reports whether a runner whose container exit was
// observed has waited beyond the given grace window without a GitHub
// completion event. Runners with no observed exit are never expired.
func (t *Tracker) ExitGraceExpired(name string, grace time.Duration, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.runners[name]
	if !ok || r.ExitObservedAt.IsZero() {
		return false
	}
	return now.Sub(r.ExitObservedAt) > grace
}

// AgeExitObservation ages a runner's recorded container-exit observation
// back by d. It exists so tests of the bounded exited-container recovery can
// simulate the passage of time without sleeping; production code never ages
// observations. It is a no-op when the runner is not tracked or has no
// recorded exit.
func (t *Tracker) AgeExitObservation(name string, d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r, ok := t.runners[name]; ok && !r.ExitObservedAt.IsZero() {
		r.ExitObservedAt = r.ExitObservedAt.Add(-d)
	}
}

// AgeStart ages a runner's recorded container start back by d. It exists so
// tests can simulate runners that started long ago without sleeping;
// production code never ages records. It is a no-op when the runner is not
// tracked.
func (t *Tracker) AgeStart(name string, d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r, ok := t.runners[name]; ok && !r.StartedAt.IsZero() {
		r.StartedAt = r.StartedAt.Add(-d)
	}
}

// AgeCreated ages a runner's record creation time back by d (see AgeStart
// for why this exists). It is a no-op when the runner is not tracked.
func (t *Tracker) AgeCreated(name string, d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r, ok := t.runners[name]; ok {
		r.CreatedAt = r.CreatedAt.Add(-d)
	}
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

// Physical returns the number of runners that physically exist or may exist,
// which is what MAX_RUNNERS bounds. It counts:
//
//   - provisioning records, including ones whose creation outcome is
//     ambiguous (a container may exist even though no ID was returned);
//   - idle and running runners;
//   - cleaning and unknown records that still reference a container.
//
// Only records confirmed to hold no container are excluded: failed records
// and cleaning/unknown records without a container ID. Unknown runners with
// a container are counted, so recovered containers whose state cannot be
// established still occupy capacity after a restart.
func (t *Tracker) Physical() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.physical()
}

func (t *Tracker) physical() int {
	n := 0
	for _, r := range t.runners {
		if holdsCapacity(r) {
			n++
		}
	}
	return n
}

func holdsCapacity(r *Runner) bool {
	switch r.Phase {
	case PhaseFailed:
		return false
	case PhaseCleaning, PhaseUnknown:
		return r.ContainerID != ""
	default:
		return true
	}
}

// CleaningWithContainer returns the number of runners being cleaned up that
// still hold a container: they count as physical but cannot serve a job.
func (t *Tracker) CleaningWithContainer() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, r := range t.runners {
		if r.Phase == PhaseCleaning && r.ContainerID != "" {
			n++
		}
	}
	return n
}

// Total returns the number of tracked runners in all phases. It includes
// records that hold no capacity; use Physical for capacity accounting.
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

// ScaleUpGap returns how many runners may be provisioned to reach the
// desired count. Physical capacity (which already includes in-flight
// provisioning) is subtracted, and the result never lets the physical count
// exceed MaxRunners. The number of simultaneously in-flight provisioning
// operations is bounded by the controller's MAX_CONCURRENT_PROVISIONING
// setting (applied by the caller), not here.
func (t *Tracker) ScaleUpGap(assignedJobs int) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	physical := t.physical()
	gap := t.policy.TotalDesired(assignedJobs) - physical
	if headroom := t.policy.MaxRunners - physical; gap > headroom {
		gap = headroom
	}
	if gap < 0 {
		return 0
	}
	return gap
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

// RegistrationTimeoutExceeded returns names of runners that started a
// container but were never authoritatively confirmed as registered with
// GitHub beyond the registration timeout. A running container is NOT
// proof of registration: the runner process may have failed to register
// (bad JIT config, network failure, image mismatch). Runners already
// confirmed registered (a GitHub lookup or a job event) are never returned.
// Runners in terminal phases (cleaning, failed) and unknown runners are
// excluded: unknown runners are never resolved by inference (their state
// requires a GitHub job event or a confirmed container exit).
func (t *Tracker) RegistrationTimeoutExceeded(timeout time.Duration, now time.Time) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []string
	for _, r := range t.runners {
		if r.Registered {
			continue
		}
		switch r.Phase {
		case PhaseProvisioning, PhaseIdle:
			// These phases assert the runner is usable; without registration
			// confirmation that assertion is unverified.
		default:
			continue
		}
		// The deadline runs from container start when known, otherwise
		// from record creation.
		ref := r.CreatedAt
		if !r.StartedAt.IsZero() {
			ref = r.StartedAt
		}
		if ref.IsZero() || now.Sub(ref) <= timeout {
			continue
		}
		out = append(out, r.Name)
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
	physical := t.physical()
	if physical <= desired {
		return nil
	}
	surplus := physical - desired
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
// removed automatically until their state is confirmed. Cleaning is the
// exception: a container already selected for removal stays in cleaning so
// its removal keeps being retried.
func (t *Tracker) Recover(name, containerID string, phase Phase, startedAt time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r, ok := t.runners[name]; ok {
		if r.ContainerID == containerID {
			return nil // already tracked, duplicate message or restart
		}
		return fmt.Errorf("runner %q tracked with container %s, discovered %s", name, r.ContainerID, containerID)
	}
	if startedAt.IsZero() && phase != PhaseCleaning {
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

// RestoreJob records the job a recovered runner was executing, from
// persisted state. It never changes the phase.
func (t *Tracker) RestoreJob(name, jobID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r, ok := t.runners[name]; ok && r.JobID == "" {
		r.JobID = jobID
	}
}

// All returns snapshots of all tracked runners keyed by name. Mutating the
// returned values does not affect tracked state.
func (t *Tracker) All() map[string]Runner {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]Runner, len(t.runners))
	for name, r := range t.runners {
		out[name] = *r
	}
	return out
}
