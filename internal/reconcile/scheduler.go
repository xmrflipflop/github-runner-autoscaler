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
	// capacity to GitHub (its remote scale set is resolved and the
	// controller is not shutting down).
	Advertisable bool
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
	// Unattributed counts managed containers that belong to no configured
	// scale set. They hold global capacity until resolved.
	Unattributed int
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
	n := len(pools)
	plan := Plan{
		Grants:    make([]int, n),
		JobGrants: make([]int, n),
		Yield:     make([]int, n),
		Advertise: make([]int, n),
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

	// 2. Warm pools, from capacity not reserved for remaining job demand.
	reserved := 0
	for i, p := range pools {
		if p.Eligible {
			reserved += remaining[i]
		}
	}
	if free-granted-reserved > 0 {
		warm := append([]int(nil), warmGap...)
		roundRobin(warm, free-reserved, false)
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

	plan.Advertise = advertise(pools, lim, plan.Cursor, plan.Grants)
	return plan
}

// Advertise computes the capacity each scale set's message session should
// advertise for the current state, with no further grants (used after a
// pass was applied, so grants that failed are not advertised).
func Advertise(pools []PoolState, lim GlobalLimits, cursor int) []int {
	if len(pools) == 0 {
		return nil
	}
	cursor = ((cursor % len(pools)) + len(pools)) % len(pools)
	return advertise(pools, lim, cursor, make([]int, len(pools)))
}

// advertise computes the capacity advertisement. Each session advertises the
// runners that can serve its jobs plus a round-robin share of the free
// global capacity, so the shares never sum to more than the free capacity.
// A scale set with room but no share advertises one probe slot so that
// GitHub assigns it a waiting job and its demand becomes visible; without
// it, a scale set blocked behind a busy one would never show demand and
// could starve. Over-advertisement is therefore bounded by one job per such
// scale set.
func advertise(pools []PoolState, lim GlobalLimits, cursor int, grants []int) []int {
	n := len(pools)
	out := make([]int, n)
	total := maxInt(lim.Unattributed, 0)
	granted := 0
	for i, p := range pools {
		total += maxInt(p.Physical, 0)
		granted += grants[i]
	}
	freeAfter := maxInt(lim.MaxRunners-total-granted, 0)
	base := make([]int, n)
	room := make([]int, n)
	head := make([]int, n)
	for i, p := range pools {
		base[i] = minInt(p.cap(), maxInt(p.Serving, 0)+grants[i])
		if p.Advertisable {
			room[i] = p.cap() - base[i]
		}
	}
	for freeAfter > 0 {
		progress := false
		for k := 0; k < n && freeAfter > 0; k++ {
			i := (cursor + k) % n
			if room[i]-head[i] > 0 {
				head[i]++
				freeAfter--
				progress = true
			}
		}
		if !progress {
			break
		}
	}
	for i, p := range pools {
		extra := head[i]
		if extra == 0 && p.Advertisable && p.cap() > base[i] {
			extra = 1
		}
		out[i] = minInt(p.cap(), base[i]+extra)
	}
	return out
}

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
