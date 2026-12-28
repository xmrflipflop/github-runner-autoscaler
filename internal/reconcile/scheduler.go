package reconcile

// PoolState is the global scheduler's view of one scale set, taken inside
// the controller's event loop.
type PoolState struct {
	ID string
	// MaxRunners is the scale set's physical limit (0 drains it).
	MaxRunners int
	// MinIdleRunners is the warm-pool target (not a reservation).
	MinIdleRunners int
	// MaxConcurrentProvisioning bounds the scale set's unresolved
	// provisioning operations.
	MaxConcurrentProvisioning int

	// Physical counts runners that exist or may exist (Tracker.Physical):
	// provisioning (including ambiguous creations), idle, running, and
	// unknown/cleaning records that still reference a container.
	Physical int
	// InFlight counts unresolved provisioning records.
	InFlight int
	// Serving counts runners that can serve a job: Physical minus runners
	// being cleaned up.
	Serving int
	// Idle counts registered idle runners (the only runners that may be
	// withdrawn to free capacity).
	Idle int

	// Assigned is GitHub's TotalAssignedJobs for the scale set. It already
	// includes running jobs.
	Assigned int
	// DemandKnown reports whether statistics were received.
	DemandKnown bool
	// Eligible reports whether the scale set may provision now: its remote
	// scale set is resolved, its session is healthy, it is not backing off
	// after provisioning failures, and the controller is not shutting down.
	Eligible bool
	// Advertisable reports whether the scale set may advertise free global
	// capacity to GitHub (its remote scale set is resolved, its message
	// session is current and the controller is not shutting down).
	Advertisable bool

	// Polling reports that a message-session long poll is outstanding;
	// Polled is the capacity (X-ScaleSetMaxCapacity) it was issued with.
	// GitHub may assign jobs against Polled until the poll returns, so that
	// capacity stays committed even if the scheduler has since lowered the
	// advertisement (listener.SetMaxRunners only affects the next poll).
	Polling bool
	Polled  int
	// Advertised is the scale set's standing advertisement: the capacity
	// its next long poll carries until a scheduling pass replaces it. The
	// replacement is atomic with poll creation (the controller's admission
	// coordinator), but grants are provisioned with network calls in
	// between, while a poll may start with the standing value at any
	// moment. Warm-pool grants therefore treat it as committed, like an
	// outstanding poll.
	Advertised int
	// Waiting reports that GitHub's statistics show jobs matching the scale
	// set that are not assigned to it yet (TotalAvailableJobs > 0). It only
	// orders demand discovery (free shares and probes); it never creates a
	// provisioning grant, which requires assigned demand.
	Waiting bool
	// ProbeEligible reports whether the scale set may receive a
	// demand-discovery probe: it is Advertisable, its statistics of the
	// current session are known, and it is not backing off after
	// provisioning failures.
	ProbeEligible bool
	// ProbeHeld reports that the scale set holds a probe lease granted by an
	// earlier pass (the caller expires leases so probes rotate).
	ProbeHeld bool
}

// cap returns the effective per-scale-set limit.
func (p PoolState) cap() int {
	if p.MaxRunners < 0 {
		return 0
	}
	return p.MaxRunners
}

// jobTarget is the number of runners the scale set needs for its assigned
// jobs alone (queued plus running), bounded by its limit.
func (p PoolState) jobTarget() int {
	if !p.DemandKnown {
		return 0
	}
	return minInt(p.cap(), maxInt(p.Assigned, 0))
}

// desired is the existing per-scale-set capacity formula:
//
//	desired = min(max_runners, assigned_jobs + min_idle_runners)
func (p PoolState) desired() int {
	if !p.DemandKnown {
		return 0
	}
	return minInt(p.cap(), maxInt(p.Assigned, 0)+maxInt(p.MinIdleRunners, 0))
}

// GlobalLimits are the limits shared by all scale sets.
type GlobalLimits struct {
	MaxRunners                int
	MaxConcurrentProvisioning int
	// Unattributed counts physical containers of this controller instance
	// that no tracker record represents: quarantined containers (ownership
	// cannot be verified, or no configured scale set owns them) and owned
	// containers not yet adopted by their scale set's tracker. They hold
	// global capacity until resolved.
	Unattributed int
	// MaxProbeSlots is the global demand-discovery probe budget: the
	// maximum number of jobs that may be admitted (advertised to GitHub)
	// beyond free physical capacity, across all scale sets.
	MaxProbeSlots int
	// Blocked suspends every new commitment: no provisioning grant, no free
	// share and no probe is advertised. Set when global capacity accounting
	// is uncertain (Docker inventory unavailable, persistent state
	// unwritable). Existing runners are preserved and still advertised.
	Blocked bool
}

// Admission summarises the job-admission commitments after a pass. All
// counts are beyond the runners that exist or are being created ("base").
type Admission struct {
	// Advertised is the sum of the advertised capacities.
	Advertised int
	// Outstanding is the sum of the capacities of outstanding long polls.
	Outstanding int
	// AssignedUnserved counts jobs GitHub counts as assigned to a scale set
	// (TotalAssignedJobs, from the latest statistics) beyond the runners
	// that exist or are being created for it. Such a job may or may not
	// have been acquired yet: GitHub counts it before acquisition, so this
	// is assigned-but-unserved, not acquired-but-unserved.
	AssignedUnserved int
	// Committed is the sum over scale sets of max(outstanding poll,
	// advertised) beyond base: the jobs GitHub may assign without a runner.
	Committed int
	// Budget is free physical capacity plus the probe budget.
	Budget int
	// Excess is how far commitments made before this pass exceeded Budget
	// (capacity consumed elsewhere after a poll was issued, a reduced limit,
	// newly discovered containers). No new commitment is made while
	// positive; it drains as outstanding polls return.
	Excess int
	// Probes is the number of probe slots advertised.
	Probes int
}

// Plan is the outcome of one scheduling pass.
type Plan struct {
	// Grants is the number of runners each scale set (by index) may
	// provision now; JobGrants of them serve assigned jobs, the rest fill
	// warm pools.
	Grants    []int
	JobGrants []int
	// Yield is the number of idle warm-pool runners each scale set should
	// withdraw (safely, through the normal idle retirement path) so that
	// waiting job demand of other scale sets can run, or so that physical
	// capacity returns within a reduced global limit.
	Yield []int
	// Advertise is the capacity each scale set's message session should
	// advertise to GitHub (listener.SetMaxRunners).
	Advertise []int
	// Cursor is the rotating round-robin cursor for the next pass.
	Cursor int

	// TotalPhysical is the global physical count before this pass's grants
	// (including unattributed containers).
	TotalPhysical int
	// Available is the global free capacity before grants (negative when
	// physical capacity exceeds a reduced limit).
	Available int
	// PendingJobDemand is assigned job demand not yet served by a runner
	// after this pass, summed over all scale sets.
	PendingJobDemand int
	// BlockedJobDemand is the part of PendingJobDemand of eligible scale
	// sets that is waiting only for global capacity.
	BlockedJobDemand int
	// OverCapacity is how far physical capacity exceeds the global limit.
	OverCapacity int

	// Probes marks the scale sets advertising a demand-discovery probe.
	Probes []bool
	// ProbeCursor is the rotating probe cursor for the next pass.
	ProbeCursor int
	// Admission summarises admission commitments after this pass.
	Admission Admission
}

// Schedule computes one global scheduling pass. It is a pure function: the
// caller applies the plan inside its serialised event loop, where each
// grant immediately becomes a provisioning record that Physical counts, so
// reservation and accounting cannot diverge.
//
// Invariants (verified by tests for arbitrary inputs):
//
//   - total physical + grants <= global max_runners (no grant while at or
//     above the limit);
//   - per scale set: physical + grants <= max_runners;
//   - unresolved provisioning + grants <= the global and per-scale-set
//     concurrency limits;
//   - ineligible scale sets receive no grants; running runners are never
//     selected for yielding (only idle runners are).
//
// Policy (work-conserving round-robin):
//
//  1. Job demand first: free slots are granted one at a time to eligible
//     scale sets with unserved assigned jobs, rotating from the cursor. The
//     cursor advances past the last scale set served, so scale sets that
//     keep submitting jobs cannot starve each other.
//  2. Warm pools second: only capacity left after reserving every eligible
//     scale set's remaining job demand fills min_idle_runners targets.
//  3. When job demand waits for global capacity (or capacity exceeds a
//     reduced limit), idle warm-pool runners of other scale sets are
//     selected for withdrawal. Running jobs are never preempted.
func Schedule(pools []PoolState, lim GlobalLimits, cursor int) Plan {
	return ScheduleRotating(pools, lim, cursor, cursor)
}

// ScheduleRotating is Schedule with an explicit probe cursor (see
// AdvertiseRotating).
func ScheduleRotating(pools []PoolState, lim GlobalLimits, cursor, probeCursor int) Plan {
	n := len(pools)
	plan := Plan{
		Grants:    make([]int, n),
		JobGrants: make([]int, n),
		Yield:     make([]int, n),
		Advertise: make([]int, n),
		Probes:    make([]bool, n),
	}
	if n == 0 {
		return plan
	}
	cursor = ((cursor % n) + n) % n
	plan.Cursor = cursor

	totalPhysical, totalInFlight := maxInt(lim.Unattributed, 0), 0
	for _, p := range pools {
		totalPhysical += maxInt(p.Physical, 0)
		totalInFlight += maxInt(p.InFlight, 0)
	}
	plan.TotalPhysical = totalPhysical
	plan.Available = lim.MaxRunners - totalPhysical
	if plan.Available < 0 {
		plan.OverCapacity = -plan.Available
	}
	free := maxInt(plan.Available, 0)
	if lim.Blocked {
		free = 0
	}
	concFree := maxInt(lim.MaxConcurrentProvisioning-totalInFlight, 0)

	jobGap := make([]int, n)
	warmGap := make([]int, n)
	for i, p := range pools {
		jobGap[i] = maxInt(p.jobTarget()-p.Physical, 0)
		warmGap[i] = maxInt(p.desired()-p.Physical, 0) - jobGap[i]
	}
	poolConc := func(i int) int {
		return pools[i].MaxConcurrentProvisioning - pools[i].InFlight - plan.Grants[i]
	}
	granted := 0

	// roundRobin grants one slot per visit to scale sets with remaining
	// need, cycling from the cursor until nothing more can be granted. It
	// returns the index of the last scale set served (-1 if none).
	roundRobin := func(need []int, budget int, job bool) int {
		last := -1
		for {
			progress := false
			for k := 0; k < n; k++ {
				i := (cursor + k) % n
				if !pools[i].Eligible || need[i] <= 0 || poolConc(i) <= 0 {
					continue
				}
				if budget-granted <= 0 || concFree-granted <= 0 {
					return last
				}
				need[i]--
				plan.Grants[i]++
				if job {
					plan.JobGrants[i]++
				}
				granted++
				last = i
				progress = true
			}
			if !progress {
				return last
			}
		}
	}

	// 1. Assigned job demand.
	remaining := append([]int(nil), jobGap...)
	if last := roundRobin(remaining, free, true); last >= 0 {
		plan.Cursor = (last + 1) % n
	}

	// 2. Warm pools, from capacity not reserved for remaining job demand
	// nor committed to OTHER scale sets' admission: their outstanding long
	// polls and their standing advertisements, which a poll may carry
	// before this pass replaces them (GitHub may assign jobs against both,
	// and those jobs must find capacity). A scale set's own commitment does
	// not block its own warm runner: that runner serves exactly the job its
	// poll may receive, so granting it turns the commitment into a runner
	// instead of adding to it.
	reserved := 0
	slack := make([]int, n)
	for i, p := range pools {
		if p.Eligible {
			reserved += remaining[i]
		}
		commit := maxInt(p.Advertised, 0)
		if p.Polling {
			commit = maxInt(commit, p.Polled)
		}
		served := minInt(p.cap(), maxInt(p.Serving, 0)+plan.JobGrants[i])
		slack[i] = maxInt(commit-served-remaining[i], 0)
	}
	totalSlack := 0
	for _, x := range slack {
		totalSlack += x
	}
	shared := free - granted - reserved - totalSlack // capacity committed to nobody
	if free-granted-reserved > 0 {
		warm := append([]int(nil), warmGap...)
		for {
			progress := false
			for k := 0; k < n; k++ {
				i := (cursor + k) % n
				if !pools[i].Eligible || warm[i] <= 0 || poolConc(i) <= 0 || concFree-granted <= 0 || free-granted-reserved <= 0 {
					continue
				}
				switch {
				case slack[i] > 0:
					slack[i]--
				case shared > 0:
					shared--
				default:
					continue
				}
				warm[i]--
				plan.Grants[i]++
				granted++
				progress = true
			}
			if !progress {
				break
			}
		}
	}

	// 3. Demand accounting and warm-pool yielding.
	globalFull := free-granted <= 0
	for i, p := range pools {
		plan.PendingJobDemand += remaining[i]
		if p.Eligible && globalFull {
			plan.BlockedJobDemand += minInt(remaining[i], maxInt(poolConc(i), 0))
		}
	}
	need := plan.BlockedJobDemand + plan.OverCapacity
	if need > 0 {
		withdrawable := make([]int, n)
		for i, p := range pools {
			// Idle runners beyond the scale set's own job demand exist only
			// for its warm pool.
			warmHeld := maxInt(p.Physical-p.jobTarget(), 0)
			withdrawable[i] = minInt(warmHeld, maxInt(p.Idle, 0))
		}
		for need > 0 {
			progress := false
			for k := 0; k < n && need > 0; k++ {
				i := (plan.Cursor + k) % n
				if withdrawable[i]-plan.Yield[i] > 0 {
					plan.Yield[i]++
					need--
					progress = true
				}
			}
			if !progress {
				break
			}
		}
	}

	adm := advertise(pools, lim, plan.Cursor, probeCursor, plan.Grants)
	plan.Advertise, plan.Probes, plan.ProbeCursor, plan.Admission = adm.out, adm.probes, adm.probeCursor, adm.Admission
	return plan
}

// Advertise computes the capacity each scale set's message session should
// advertise for the current state, with no further grants (used after a
// pass was applied, so grants that failed are not advertised).
func Advertise(pools []PoolState, lim GlobalLimits, cursor int) []int {
	return AdvertiseRotating(pools, lim, cursor, cursor).Advertise
}

// AdvertiseResult is the outcome of AdvertiseRotating.
type AdvertiseResult struct {
	Advertise   []int
	Probes      []bool
	ProbeCursor int
	Admission   Admission
}

// AdvertiseRotating is Advertise with an explicit probe cursor, returning
// the probes and the admission summary as well.
func AdvertiseRotating(pools []PoolState, lim GlobalLimits, cursor, probeCursor int) AdvertiseResult {
	n := len(pools)
	if n == 0 {
		return AdvertiseResult{}
	}
	cursor = ((cursor % n) + n) % n
	adm := advertise(pools, lim, cursor, probeCursor, make([]int, n))
	return AdvertiseResult{Advertise: adm.out, Probes: adm.probes, ProbeCursor: adm.probeCursor, Admission: adm.Admission}
}

type advertisement struct {
	out         []int
	probes      []bool
	probeCursor int
	Admission
}

// advertise computes the job-admission policy: the capacity each scale
// set's message session advertises to GitHub (X-ScaleSetMaxCapacity).
//
// GitHub assigns a scale set jobs up to its advertised capacity; an
// assigned job is counted in TotalAssignedJobs before it is offered for
// acquisition (verified live), so the advertisement - not the acquisition -
// is the admission decision. Every scale set advertises its base (runners
// that exist or are being created for it, which serve its admitted jobs)
// plus admission beyond base drawn from one global budget:
//
//	budget = free physical capacity + max_probe_slots
//
// Commitments are accounted per scale set as max(outstanding poll,
// advertisement) beyond base, because a long poll issued with an older,
// higher advertisement can still receive assignments until it returns, and
// jobs already assigned without a runner (unserved) stay admitted. The pass
// keeps the sum of commitments within the budget:
//
//  1. Unserved assigned jobs keep their admission (they are advertised, so
//     the advertisement never undercuts GitHub's own count).
//  2. Free shares: free physical capacity is advertised round-robin from the
//     cursor, scale sets whose statistics show unassigned waiting jobs
//     first, so every share is backed by a free runner slot.
//  3. Probes: up to max_probe_slots scale sets that have room but no share
//     and no unserved job advertise one extra slot so GitHub assigns them a
//     waiting job and their demand becomes visible (without it a scale set
//     blocked behind a busy one would never show demand and could starve).
//     Lease holders keep their probe; new probes rotate from the probe
//     cursor, waiting scale sets first. A probe is the only admission not
//     backed by free capacity, so at most max_probe_slots jobs are admitted
//     beyond physical capacity.
//
// When earlier commitments already exceed the budget (capacity was consumed
// by another scale set after a poll was issued, the limit was reduced, or
// unattributed containers appeared), no new commitment is made at all; the
// excess drains as the outstanding polls return. When the global limit is
// exceeded or accounting is uncertain (Blocked) no share and no probe is
// advertised. Existing runners are always advertised: lowering an
// advertisement never preempts work.
func advertise(pools []PoolState, lim GlobalLimits, cursor, probeCursor int, grants []int) advertisement {
	n := len(pools)
	a := advertisement{out: make([]int, n), probes: make([]bool, n)}
	probeCursor = ((probeCursor % n) + n) % n
	a.probeCursor = probeCursor

	total := maxInt(lim.Unattributed, 0)
	granted := 0
	for i, p := range pools {
		total += maxInt(p.Physical, 0)
		granted += grants[i]
	}
	free := maxInt(lim.MaxRunners-total-granted, 0)
	probeBudget := maxInt(lim.MaxProbeSlots, 0)
	if lim.MaxRunners-total < 0 || lim.Blocked {
		probeBudget = 0
	}
	if lim.Blocked {
		free = 0
	}
	budget := free + probeBudget

	base := make([]int, n)
	held := make([]int, n)
	extra := make([]int, n) // advertised admission beyond base
	committed := 0
	for i, p := range pools {
		base[i] = minInt(p.cap(), maxInt(p.Serving, 0)+grants[i])
		if p.Polling {
			held[i] = maxInt(p.Polled-base[i], 0)
			a.Outstanding += maxInt(p.Polled, 0)
		}
		if p.DemandKnown {
			unserved := maxInt(minInt(p.cap(), p.Assigned)-base[i], 0)
			extra[i] = unserved
			a.AssignedUnserved += maxInt(p.Assigned-maxInt(p.Serving, 0)-grants[i], 0)
		}
		committed += maxInt(held[i], extra[i])
	}
	a.Budget = budget
	a.Excess = maxInt(committed-budget, 0)

	// cost of advertising one more slot for pool i: commitments only grow
	// when the advertisement exceeds what the outstanding poll holds.
	cost := func(i int) int {
		return maxInt(held[i], extra[i]+1) - maxInt(held[i], extra[i])
	}
	room := func(i int) bool { return pools[i].Advertisable && base[i]+extra[i] < pools[i].cap() }
	order := func(start int, pick func(int) bool) []int {
		var out []int
		for k := 0; k < n; k++ {
			if i := (start + k) % n; pick(i) {
				out = append(out, i)
			}
		}
		return out
	}

	if a.Excess == 0 && free > 0 {
		// 2. Free shares, one slot per visit, waiting scale sets first.
		for _, tier := range [][]int{
			order(cursor, func(i int) bool { return pools[i].Waiting }),
			order(cursor, func(i int) bool { return !pools[i].Waiting }),
		} {
			for {
				progress := false
				for _, i := range tier {
					if !room(i) {
						continue
					}
					c := cost(i)
					if c > 0 && committed+c > free {
						continue
					}
					extra[i]++
					committed += c
					progress = true
				}
				if !progress {
					break
				}
			}
		}
	}

	if a.Excess == 0 && probeBudget > 0 {
		// 3. Probes: lease holders first, then waiting scale sets, then the
		// others, rotating from the probe cursor.
		candidate := func(i int) bool { return pools[i].ProbeEligible && extra[i] == 0 && room(i) }
		probes := 0
		last := -1
		for _, tier := range [][]int{
			order(probeCursor, func(i int) bool { return pools[i].ProbeHeld }),
			order(probeCursor, func(i int) bool { return !pools[i].ProbeHeld && pools[i].Waiting }),
			order(probeCursor, func(i int) bool { return !pools[i].ProbeHeld && !pools[i].Waiting }),
		} {
			for _, i := range tier {
				if probes >= probeBudget || !candidate(i) {
					continue
				}
				c := cost(i)
				if committed+c > budget {
					continue
				}
				extra[i]++
				committed += c
				a.probes[i] = true
				probes++
				if !pools[i].ProbeHeld {
					last = i
				}
			}
		}
		a.Probes = probes
		if last >= 0 {
			a.probeCursor = (last + 1) % n
		}
	}

	for i, p := range pools {
		a.out[i] = base[i]
		if p.Advertisable {
			a.out[i] = minInt(p.cap(), base[i]+extra[i])
		}
		a.Advertised += a.out[i]
	}
	a.Committed = committed
	return a
}

// ProbeLeases keeps a demand-discovery probe with the scale set it was
// granted to until that scale set completed a long poll issued while it held
// the probe (or maxAge passed), so probes rotate at long-poll granularity: a
// probe that moved on every scheduling pass would never be carried by a poll.
// Expired holders are not preferred again, and the probe cursor already moved
// past them, so a probe that did not produce an assignment rotates to the
// next waiting scale set. The zero value is ready to use; it is owned by the
// caller's event loop.
type ProbeLeases struct {
	leases map[string]probeLease
}

type probeLease struct {
	polls   uint64 // completed polls of the holder when the lease began
	granted int64  // unix nanoseconds
}

// Held reports whether id holds an unexpired lease, given the number of long
// polls it has completed so far. A lease expires once two more polls
// completed (the one possibly outstanding at grant time, then one issued
// with the probe) or after maxAge.
func (l *ProbeLeases) Held(id string, polls uint64, nowUnixNano int64, maxAge int64) bool {
	ls, ok := l.leases[id]
	if !ok {
		return false
	}
	if polls >= ls.polls+2 || nowUnixNano-ls.granted >= maxAge {
		delete(l.leases, id)
		return false
	}
	return true
}

// Update records the probes of a pass: new probe holders start a lease,
// scale sets that no longer advertise a probe lose theirs.
func (l *ProbeLeases) Update(ids []string, probes []bool, polls []uint64, nowUnixNano int64) {
	if l.leases == nil {
		l.leases = map[string]probeLease{}
	}
	for i, id := range ids {
		if !probes[i] {
			delete(l.leases, id)
			continue
		}
		if _, ok := l.leases[id]; !ok {
			l.leases[id] = probeLease{polls: polls[i], granted: nowUnixNano}
		}
	}
}

// Count returns the number of active leases.
func (l *ProbeLeases) Count() int { return len(l.leases) }

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
