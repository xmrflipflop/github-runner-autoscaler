package reconcile

import (
	"math/rand"
	"testing"
)

func pool(id string, maxRunners, assigned int) PoolState {
	return PoolState{
		ID: id, MaxRunners: maxRunners, MaxConcurrentProvisioning: 10,
		Assigned: assigned, DemandKnown: true, Eligible: true, Advertisable: true, ProbeEligible: true,
	}
}

// probeLimits returns global limits with the default probe budget (1).
func probeLimits(maxRunners, maxConcurrent int) GlobalLimits {
	return GlobalLimits{MaxRunners: maxRunners, MaxConcurrentProvisioning: maxConcurrent, MaxProbeSlots: 1}
}

func sum(v []int) int {
	t := 0
	for _, x := range v {
		t += x
	}
	return t
}

// TestScheduleSpecExample is the allocation from the specification:
// global 4, repo-a 3, repo-b 2, repo-c 1, all with plenty of demand. The
// valid allocation is 2/1/1; the per-scale-set sum (6) must never be used.
func TestScheduleSpecExample(t *testing.T) {
	pools := []PoolState{pool("repo-a", 3, 10), pool("repo-b", 2, 10), pool("repo-c", 1, 10)}
	plan := Schedule(pools, GlobalLimits{MaxRunners: 4, MaxConcurrentProvisioning: 10}, 0)
	if got := plan.Grants; got[0] != 2 || got[1] != 1 || got[2] != 1 {
		t.Fatalf("grants = %v, want [2 1 1]", got)
	}
	if plan.PendingJobDemand != 2 { // within each scale set's own limit: a 3-2, b 2-1, c 1-1
		t.Fatalf("pending job demand = %d", plan.PendingJobDemand)
	}
}

func TestScheduleWorkConserving(t *testing.T) {
	// Only repo-a has demand: it may use all otherwise unused capacity up
	// to its own limit.
	pools := []PoolState{pool("repo-a", 3, 10), pool("repo-b", 2, 0), pool("repo-c", 1, 0)}
	plan := Schedule(pools, GlobalLimits{MaxRunners: 4, MaxConcurrentProvisioning: 10}, 1)
	if plan.Grants[0] != 3 || sum(plan.Grants) != 3 {
		t.Fatalf("grants = %v, want repo-a to take 3 (its limit)", plan.Grants)
	}
	// With a larger own limit it takes the whole global capacity.
	pools[0].MaxRunners = 10
	plan = Schedule(pools, GlobalLimits{MaxRunners: 4, MaxConcurrentProvisioning: 10}, 1)
	if plan.Grants[0] != 4 {
		t.Fatalf("grants = %v, want all 4 global slots for the only scale set with demand", plan.Grants)
	}
}

func TestScheduleConcurrencyLimits(t *testing.T) {
	pools := []PoolState{pool("a", 4, 4), pool("b", 4, 4)}
	pools[0].MaxConcurrentProvisioning = 1
	pools[1].InFlight, pools[1].Physical, pools[1].Serving = 1, 1, 1
	plan := Schedule(pools, GlobalLimits{MaxRunners: 8, MaxConcurrentProvisioning: 2}, 0)
	// Global concurrency 2 with one already in flight leaves 1 grant.
	if sum(plan.Grants) != 1 {
		t.Fatalf("grants = %v, want 1 (global concurrency)", plan.Grants)
	}
	plan = Schedule(pools, GlobalLimits{MaxRunners: 8, MaxConcurrentProvisioning: 10}, 0)
	if plan.Grants[0] != 1 {
		t.Fatalf("grants = %v, want a limited by its own concurrency (1)", plan.Grants)
	}
}

func TestScheduleIneligibleAndUnattributedHoldCapacity(t *testing.T) {
	down := pool("down", 4, 4)
	down.Eligible, down.Advertisable = false, false
	down.Physical, down.Serving = 2, 2 // runners of a scale set whose session failed
	pools := []PoolState{down, pool("up", 4, 4)}
	plan := Schedule(pools, GlobalLimits{MaxRunners: 4, MaxConcurrentProvisioning: 10, Unattributed: 1}, 0)
	if plan.Grants[0] != 0 {
		t.Fatal("ineligible scale set received a grant")
	}
	if plan.Grants[1] != 1 {
		t.Fatalf("grants = %v, want 1 (4 - 2 runners of the failed scale set - 1 unattributed)", plan.Grants)
	}
	if plan.Advertise[0] != 2 {
		t.Fatalf("failed scale set advertises %d, want only its existing runners", plan.Advertise[0])
	}
}

func TestScheduleUnknownDemandProvisionsNothing(t *testing.T) {
	p := pool("a", 4, 0)
	p.DemandKnown, p.MinIdleRunners = false, 2
	plan := Schedule([]PoolState{p}, GlobalLimits{MaxRunners: 4, MaxConcurrentProvisioning: 4}, 0)
	if sum(plan.Grants) != 0 {
		t.Fatalf("grants = %v without statistics", plan.Grants)
	}
}

// TestScheduleJobDemandBeforeWarmPool verifies warm pools only use
// capacity left after job demand, and that warm-pool runners occupying the
// capacity are selected for withdrawal when another scale set has waiting
// jobs.
func TestScheduleJobDemandBeforeWarmPool(t *testing.T) {
	warm := pool("warm", 4, 0)
	warm.MinIdleRunners = 2
	jobs := pool("jobs", 4, 3)
	plan := Schedule([]PoolState{warm, jobs}, GlobalLimits{MaxRunners: 4, MaxConcurrentProvisioning: 10}, 0)
	if plan.Grants[1] != 3 || plan.Grants[0] != 1 {
		t.Fatalf("grants = %v, want jobs=3 first, warm=1 with the remainder", plan.Grants)
	}

	// Warm pool already holds 2 idle runners; jobs holds 2 running and has
	// 2 more assigned jobs waiting. The global limit is reached.
	warm.Physical, warm.Serving, warm.Idle = 2, 2, 2
	jobs.Assigned, jobs.Physical, jobs.Serving = 4, 2, 2
	plan = Schedule([]PoolState{warm, jobs}, GlobalLimits{MaxRunners: 4, MaxConcurrentProvisioning: 10}, 0)
	if sum(plan.Grants) != 0 {
		t.Fatalf("grants = %v at the global limit", plan.Grants)
	}
	if plan.BlockedJobDemand != 2 || plan.Yield[0] != 2 || plan.Yield[1] != 0 {
		t.Fatalf("blocked=%d yield=%v, want both warm runners withdrawn for 2 waiting jobs", plan.BlockedJobDemand, plan.Yield)
	}

	// Job demand blocked only by its own concurrency still reserves
	// capacity: the warm pool must not take it.
	warm.Physical, warm.Serving, warm.Idle = 0, 0, 0
	jobs = pool("jobs", 4, 3)
	jobs.MaxConcurrentProvisioning = 1
	plan = Schedule([]PoolState{warm, jobs}, GlobalLimits{MaxRunners: 4, MaxConcurrentProvisioning: 10}, 0)
	if plan.Grants[1] != 1 || plan.Grants[0] != 1 {
		t.Fatalf("grants = %v, want jobs=1 and warm=1 (2 slots reserved for jobs' remaining demand)", plan.Grants)
	}
}

func TestScheduleNeverYieldsRunningRunners(t *testing.T) {
	busy := pool("busy", 4, 3)
	busy.Physical, busy.Serving, busy.Idle = 4, 4, 1 // 3 running for 3 jobs, 1 warm idle
	waiting := pool("waiting", 4, 2)
	plan := Schedule([]PoolState{busy, waiting}, GlobalLimits{MaxRunners: 4, MaxConcurrentProvisioning: 10}, 0)
	if plan.Yield[0] != 1 {
		t.Fatalf("yield = %v, want only the single idle warm runner", plan.Yield)
	}
}

// TestScheduleReducedGlobalLimit verifies a reduced limit never terminates
// running jobs, blocks provisioning and reports over-capacity, withdrawing
// warm idle runners only.
func TestScheduleReducedGlobalLimit(t *testing.T) {
	a := pool("a", 4, 2)
	a.Physical, a.Serving, a.Idle = 3, 3, 1 // 2 running jobs, 1 warm idle
	b := pool("b", 4, 2)
	b.Physical, b.Serving = 2, 2 // 2 running jobs
	plan := Schedule([]PoolState{a, b}, GlobalLimits{MaxRunners: 2, MaxConcurrentProvisioning: 10}, 0)
	if sum(plan.Grants) != 0 {
		t.Fatalf("grants = %v while over capacity", plan.Grants)
	}
	if plan.OverCapacity != 3 {
		t.Fatalf("over capacity = %d, want 3", plan.OverCapacity)
	}
	if plan.Yield[0] != 1 || plan.Yield[1] != 0 {
		t.Fatalf("yield = %v, want only a's idle warm runner", plan.Yield)
	}
}

func TestScheduleDrainingScaleSet(t *testing.T) {
	d := pool("drain", 0, 5)
	d.Physical, d.Serving = 1, 1
	plan := Schedule([]PoolState{d}, GlobalLimits{MaxRunners: 4, MaxConcurrentProvisioning: 4}, 0)
	if plan.Grants[0] != 0 || plan.Advertise[0] != 0 {
		t.Fatalf("draining scale set: grants=%d advertise=%d, want 0/0", plan.Grants[0], plan.Advertise[0])
	}
}

// TestScheduleAdvertisement verifies sessions never jointly advertise the
// global capacity more than once: free capacity is shared, and probes beyond
// it are bounded by the global probe budget, not one per scale set.
func TestScheduleAdvertisement(t *testing.T) {
	// Single scale set: advertises its whole limit, like 1.x did.
	single := Schedule([]PoolState{pool("only", 2, 0)}, GlobalLimits{MaxRunners: 2, MaxConcurrentProvisioning: 2}, 0)
	if single.Advertise[0] != 2 {
		t.Fatalf("single scale set advertises %d, want MAX_RUNNERS (2)", single.Advertise[0])
	}

	pools := []PoolState{pool("a", 3, 0), pool("b", 2, 0), pool("c", 1, 0)}
	plan := Schedule(pools, GlobalLimits{MaxRunners: 4, MaxConcurrentProvisioning: 4}, 0)
	if got := sum(plan.Advertise); got != 4 {
		t.Fatalf("idle sessions advertise %v (sum %d), want the free capacity 4 shared, not 6", plan.Advertise, got)
	}
	// All capacity in use: one probe slot in total (the budget), not one
	// per scale set; without a budget no probe at all.
	pools[0].Physical, pools[0].Serving, pools[0].Assigned = 3, 3, 3
	pools[1].Physical, pools[1].Serving, pools[1].Assigned = 1, 1, 1
	plan = Schedule(pools, probeLimits(4, 4), 0)
	if plan.Advertise[0] != 3 || sum(plan.Advertise) != 5 || plan.Admission.Probes != 1 {
		t.Fatalf("advertise = %v probes=%d, want [3 ...] summing to 4 runners + 1 probe", plan.Advertise, plan.Admission.Probes)
	}
	plan = Schedule(pools, GlobalLimits{MaxRunners: 4, MaxConcurrentProvisioning: 4}, 0)
	if sum(plan.Advertise) != 4 || plan.Admission.Probes != 0 {
		t.Fatalf("advertise = %v with max_probe_slots 0, want exactly the 4 runners", plan.Advertise)
	}
	// Runners being cleaned up cannot serve jobs and are not advertised.
	c := pool("c", 2, 0)
	c.Physical, c.Serving = 2, 0
	plan = Schedule([]PoolState{c}, probeLimits(2, 2), 0)
	if plan.Advertise[0] != 1 {
		t.Fatalf("advertise = %v, want only the probe while both runners are cleaned up", plan.Advertise)
	}
}

// TestScheduleInvariantsRandomised checks the hard invariants for random
// inputs, including outstanding polls, unserved jobs, probe leases, blocked
// accounting and reduced limits.
func TestScheduleInvariantsRandomised(t *testing.T) {
	rng := rand.New(rand.NewSource(42)) //nolint:gosec // deterministic test data
	for iter := 0; iter < 50000; iter++ {
		n := 1 + rng.Intn(6)
		lim := GlobalLimits{
			MaxRunners: 1 + rng.Intn(8), MaxConcurrentProvisioning: 1 + rng.Intn(4), Unattributed: rng.Intn(2),
			MaxProbeSlots: rng.Intn(3), Blocked: rng.Intn(8) == 0,
		}
		pools := make([]PoolState, n)
		for i := range pools {
			maxR := rng.Intn(5)
			phys := rng.Intn(maxR + 3)
			inflight := rng.Intn(phys + 1)
			idle := rng.Intn(phys - inflight + 1)
			adv := rng.Intn(4) > 0
			pools[i] = PoolState{
				MaxRunners: maxR, MinIdleRunners: rng.Intn(maxR + 1), MaxConcurrentProvisioning: 1 + rng.Intn(3),
				Physical: phys, InFlight: inflight, Serving: phys - rng.Intn(phys+1-inflight), Idle: idle,
				Assigned: rng.Intn(8), DemandKnown: rng.Intn(5) > 0, Eligible: rng.Intn(4) > 0, Advertisable: adv,
				Polling: adv && rng.Intn(2) == 0, Polled: rng.Intn(6), Advertised: rng.Intn(4), Waiting: rng.Intn(3) == 0,
				ProbeEligible: adv && rng.Intn(4) > 0, ProbeHeld: rng.Intn(5) == 0,
			}
			if lim.Blocked {
				pools[i].Eligible = false
			}
		}
		plan := ScheduleRotating(pools, lim, rng.Intn(10), rng.Intn(10))
		total, inflight := lim.Unattributed, 0
		for i, p := range pools {
			total += p.Physical
			inflight += p.InFlight
			g := plan.Grants[i]
			if g < 0 || (g > 0 && !p.Eligible) {
				t.Fatalf("iter %d: pool %d grant %d eligible=%v", iter, i, g, p.Eligible)
			}
			if g > 0 && p.Physical+g > p.MaxRunners {
				t.Fatalf("iter %d: pool %d exceeds its limit: physical %d + %d > %d", iter, i, p.Physical, g, p.MaxRunners)
			}
			if g > 0 && p.InFlight+g > p.MaxConcurrentProvisioning {
				t.Fatalf("iter %d: pool %d exceeds its concurrency", iter, i)
			}
			if plan.Yield[i] > p.Idle {
				t.Fatalf("iter %d: pool %d yields %d of %d idle runners", iter, i, plan.Yield[i], p.Idle)
			}
			if plan.Advertise[i] > maxInt(p.MaxRunners, 0) || plan.Advertise[i] < 0 {
				t.Fatalf("iter %d: pool %d advertises %d above its limit %d", iter, i, plan.Advertise[i], p.MaxRunners)
			}
			if plan.Probes[i] && (!p.ProbeEligible || !p.Advertisable) {
				t.Fatalf("iter %d: pool %d received a probe while not probe-eligible", iter, i)
			}
		}
		granted := sum(plan.Grants)
		if granted > 0 && total+granted > lim.MaxRunners {
			t.Fatalf("iter %d: global limit exceeded: %d + %d > %d", iter, total, granted, lim.MaxRunners)
		}
		if granted > 0 && inflight+granted > lim.MaxConcurrentProvisioning {
			t.Fatalf("iter %d: global concurrency exceeded", iter)
		}

		// Admission: commitments (max of outstanding poll and advertisement
		// beyond base, and unserved assigned jobs) never exceed free
		// capacity plus the probe budget, unless commitments made earlier
		// already did - then nothing new is admitted.
		free := maxInt(lim.MaxRunners-total-granted, 0)
		probeBudget := lim.MaxProbeSlots
		if lim.MaxRunners-total < 0 || lim.Blocked {
			probeBudget = 0
		}
		if lim.Blocked {
			free = 0
		}
		before, after, probes := 0, 0, 0
		for i, p := range pools {
			base := minInt(p.MaxRunners, p.Serving+plan.Grants[i])
			held := 0
			if p.Polling {
				held = maxInt(p.Polled-base, 0)
			}
			unserved := 0
			if p.DemandKnown {
				unserved = maxInt(minInt(p.MaxRunners, p.Assigned)-base, 0)
			}
			extra := maxInt(plan.Advertise[i]-base, 0)
			before += maxInt(held, unserved)
			after += maxInt(held, maxInt(extra, unserved))
			if plan.Probes[i] {
				probes++
			}
		}
		if probes > probeBudget {
			t.Fatalf("iter %d: %d probes exceed the budget %d", iter, probes, probeBudget)
		}
		if before <= free+probeBudget {
			if after > free+probeBudget {
				t.Fatalf("iter %d: commitments %d exceed free %d + probe budget %d", iter, after, free, probeBudget)
			}
		} else if after != before {
			t.Fatalf("iter %d: new admission (%d -> %d) while earlier commitments exceed the budget %d", iter, before, after, free+probeBudget)
		}
		if plan.Admission.Excess != maxInt(before-free-probeBudget, 0) {
			t.Fatalf("iter %d: excess %d, want %d", iter, plan.Admission.Excess, maxInt(before-free-probeBudget, 0))
		}
	}
}

// simPool models one scale set and GitHub's assignment for the
// starvation simulation.
type simPool struct {
	queued  int // jobs waiting at GitHub, not yet assigned
	running int // runners, each executing one job
	adv     int // advertised capacity
	served  int
}

// TestScheduleNoStarvation simulates two scale sets sharing the global
// capacity where scale set A always has a deep queue and starts holding
// every slot (and advertising all of them). GitHub assigns a scale set at
// most its advertised capacity, so a freed slot is immediately re-demanded
// by A. Without the probe slot B's demand would never become visible and B
// would starve; the simulation asserts B is served throughout.
func TestScheduleNoStarvation(t *testing.T) {
	sims := []*simPool{{queued: 1 << 20, running: 4, adv: 4}, {}}
	cursor := 0
	rng := rand.New(rand.NewSource(7)) //nolint:gosec // deterministic test data
	for step := 0; step < 2000; step++ {
		if step%10 == 0 {
			sims[1].queued++ // B submits a job every 10 steps
		}
		// One running job completes per step (if any).
		if i := rng.Intn(2); sims[i].running > 0 {
			sims[i].running--
		} else if sims[1-i].running > 0 {
			sims[1-i].running--
		}
		pools := make([]PoolState, len(sims))
		for i, s := range sims {
			assigned := s.running + minInt(s.queued, maxInt(s.adv-s.running, 0))
			pools[i] = pool(string(rune('a'+i)), 4, assigned)
			pools[i].Physical, pools[i].Serving = s.running, s.running
		}
		plan := Schedule(pools, probeLimits(4, 4), cursor)
		cursor = plan.Cursor
		for i, s := range sims {
			s.adv = plan.Advertise[i]
			g := minInt(plan.Grants[i], s.queued)
			s.queued -= g
			s.running += g
			s.served += g
		}
		if sims[0].running+sims[1].running > 4 {
			t.Fatalf("step %d: global limit exceeded", step)
		}
	}
	if sims[1].served < 150 {
		t.Fatalf("B served %d of %d submitted jobs: starved by A", sims[1].served, 200)
	}
	if sims[1].queued > 3 {
		t.Fatalf("B's queue grew to %d: not making progress", sims[1].queued)
	}
	if sims[0].served == 0 {
		t.Fatal("A starved")
	}
}

// TestScheduleRoundRobinRotates verifies the cursor rotates between passes
// so contending scale sets alternate when one slot frees at a time.
func TestScheduleRoundRobinRotates(t *testing.T) {
	cursor := 0
	counts := map[int]int{}
	for i := 0; i < 30; i++ {
		pools := []PoolState{pool("a", 4, 4), pool("b", 4, 4), pool("c", 4, 4)}
		for j := range pools {
			pools[j].Physical, pools[j].Serving = 1, 1
		}
		// 3 physical of 4: exactly one free slot each pass.
		plan := Schedule(pools, GlobalLimits{MaxRunners: 4, MaxConcurrentProvisioning: 4}, cursor)
		cursor = plan.Cursor
		for j, g := range plan.Grants {
			counts[j] += g
		}
	}
	if counts[0] != 10 || counts[1] != 10 || counts[2] != 10 {
		t.Fatalf("grants per scale set over 30 passes = %v, want 10 each", counts)
	}
}

// TestScheduleOwnPollDoesNotBlockOwnWarmPool: a scale set's own outstanding
// poll (advertising the free slot) must not block its own warm-pool runner
// (live E2E TestStaleRunnerRecovery deadlocked: desired 1, physical 0,
// polled 1, never granted), while another scale set's poll commitment still
// reserves capacity against warm pools.
func TestScheduleOwnPollDoesNotBlockOwnWarmPool(t *testing.T) {
	p := pool("only", 2, 0)
	p.MinIdleRunners = 1
	p.Polling, p.Polled = true, 2 // its idle poll advertises both free slots
	plan := Schedule([]PoolState{p}, probeLimits(2, 2), 0)
	if plan.Grants[0] != 1 {
		t.Fatalf("grants = %v, want the warm runner despite its own outstanding poll", plan.Grants)
	}

	other := pool("other", 2, 0)
	other.Polling, other.Polled = true, 1 // holds the only free slot
	warm := pool("warm", 2, 0)
	warm.MinIdleRunners = 1
	plan = Schedule([]PoolState{other, warm}, probeLimits(1, 1), 0)
	if plan.Grants[1] != 0 {
		t.Fatalf("grants = %v, want the slot committed to the other scale set's poll kept", plan.Grants)
	}
}

// TestScheduleStandingAdvertisementBlocksOtherWarmPools: grants are
// provisioned after the plan (with network calls), while a scale set's
// listener may start a poll with its standing advertisement at any moment.
// Capacity advertised to another scale set is therefore committed against
// warm pools even when no poll is outstanding at planning time; a scale
// set's own advertisement never blocks its own warm runner.
func TestScheduleStandingAdvertisementBlocksOtherWarmPools(t *testing.T) {
	other := pool("other", 2, 0)
	other.Advertised = 1 // standing free share, between two polls
	warm := pool("warm", 2, 0)
	warm.MinIdleRunners = 1
	plan := Schedule([]PoolState{other, warm}, probeLimits(1, 1), 0)
	if plan.Grants[1] != 0 {
		t.Fatalf("grants = %v, want the slot advertised to the other scale set kept", plan.Grants)
	}

	other.Advertised = 0
	plan = Schedule([]PoolState{other, warm}, probeLimits(1, 1), 0)
	if plan.Grants[1] != 1 {
		t.Fatalf("grants = %v, want the warm runner once nothing is advertised elsewhere", plan.Grants)
	}

	warm.Advertised = 1 // its own standing advertisement
	plan = Schedule([]PoolState{other, warm}, probeLimits(1, 1), 0)
	if plan.Grants[1] != 1 {
		t.Fatalf("grants = %v, want the warm runner despite its own advertisement", plan.Grants)
	}
}
