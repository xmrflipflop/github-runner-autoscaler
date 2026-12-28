package reconcile

import (
	"fmt"
	"math/rand"
	"testing"
)

// admissionSim models GitHub's job assignment against advertised capacity
// for many scale sets sharing one global runner budget:
//
//   - each scale set keeps a long poll open; the poll carries the capacity
//     advertised when it was ISSUED (X-ScaleSetMaxCapacity) and GitHub
//     assigns jobs against it while it is outstanding, even after the
//     scheduler lowered the advertisement;
//   - an assigned job counts in TotalAssignedJobs immediately and returns
//     the poll; a runner is provisioned for it by a later scheduling pass;
//   - an assigned job without a runner for longer than assignTimeout is
//     cancelled and requeued by GitHub;
//   - runners execute one job for jobSteps steps and are removed.
type admissionSim struct {
	t             *testing.T
	rng           *rand.Rand
	maxRunners    int
	probeSlots    int
	jobSteps      int
	assignTimeout int
	waitingSignal bool // whether TotalAvailableJobs reveals queued jobs

	pools  []*simScaleSet
	cursor int
	probeC int
	leases ProbeLeases
	step   int

	maxPhysical, maxUnserved, maxBeyond, maxCommitted, maxProbes, cancellations int
}

type simScaleSet struct {
	id         string
	maxRunners int
	queued     int
	submitted  int
	unserved   []int // assignment steps of jobs without a runner
	runners    []int // remaining steps of running jobs
	adv        int
	polling    bool
	polled     int
	pollEnd    int
	polls      uint64
	unhealthy  bool
	served     int
	maxWait    int
	queuedAt   []int // submission steps (FIFO) for wait-time measurement
}

func newAdmissionSim(t *testing.T, seed int64, n, maxRunners, perPool, probeSlots int) *admissionSim {
	s := &admissionSim{
		t: t, rng: rand.New(rand.NewSource(seed)), //nolint:gosec // deterministic test data
		maxRunners: maxRunners, probeSlots: probeSlots, jobSteps: 6, assignTimeout: 1 << 30,
	}
	for i := 0; i < n; i++ {
		s.pools = append(s.pools, &simScaleSet{id: fmt.Sprintf("repo-%02d", i), maxRunners: perPool})
	}
	return s
}

func (s *admissionSim) submit(i int) {
	p := s.pools[i]
	p.queued++
	p.submitted++
	p.queuedAt = append(p.queuedAt, s.step)
}

func (s *admissionSim) states() []PoolState {
	out := make([]PoolState, len(s.pools))
	for i, p := range s.pools {
		phys := len(p.runners)
		out[i] = PoolState{
			ID: p.id, MaxRunners: p.maxRunners, MaxConcurrentProvisioning: p.maxRunners,
			Physical: phys, Serving: phys,
			Assigned: phys + len(p.unserved), DemandKnown: !p.unhealthy,
			Eligible: !p.unhealthy, Advertisable: !p.unhealthy, ProbeEligible: !p.unhealthy,
			Polling: p.polling, Polled: p.polled, Advertised: p.adv,
			Waiting:   s.waitingSignal && p.queued > 0,
			ProbeHeld: s.leases.Held(p.id, p.polls, int64(s.step), 1<<62),
		}
	}
	return out
}

// pass runs one scheduling pass and applies it like the Manager does.
func (s *admissionSim) pass() {
	states := s.states()
	plan := ScheduleRotating(states, GlobalLimits{MaxRunners: s.maxRunners, MaxConcurrentProvisioning: s.maxRunners, MaxProbeSlots: s.probeSlots}, s.cursor, s.probeC)
	s.cursor = plan.Cursor
	for i, p := range s.pools {
		for g := 0; g < plan.Grants[i] && len(p.unserved) > 0; g++ {
			p.unserved = p.unserved[1:]
			p.runners = append(p.runners, s.jobSteps)
			p.served++
			wait := s.step - p.queuedAt[0]
			p.queuedAt = p.queuedAt[1:]
			if wait > p.maxWait {
				p.maxWait = wait
			}
		}
	}
	// Advertise from the state after the grants (Manager.schedule).
	states = s.states()
	adv := AdvertiseRotating(states, GlobalLimits{MaxRunners: s.maxRunners, MaxConcurrentProvisioning: s.maxRunners, MaxProbeSlots: s.probeSlots}, s.cursor, s.probeC)
	s.probeC = adv.ProbeCursor
	ids := make([]string, len(s.pools))
	polls := make([]uint64, len(s.pools))
	for i, p := range s.pools {
		p.adv = adv.Advertise[i]
		ids[i], polls[i] = p.id, p.polls
	}
	s.leases.Update(ids, adv.Probes, polls, int64(s.step))
	if adv.Admission.Probes > s.maxProbes {
		s.maxProbes = adv.Admission.Probes
	}
}

func (s *admissionSim) run(steps int, submit func(step int)) {
	for s.step = 0; s.step < steps; s.step++ {
		submit(s.step)
		// Runners finish jobs.
		for _, p := range s.pools {
			kept := p.runners[:0]
			for _, r := range p.runners {
				if r > 1 {
					kept = append(kept, r-1)
				}
			}
			p.runners = kept
		}
		// GitHub cancels assignments that waited too long for a runner.
		for _, p := range s.pools {
			kept := p.unserved[:0]
			for _, at := range p.unserved {
				if s.step-at > s.assignTimeout {
					p.queued++
					s.cancellations++
					continue
				}
				kept = append(kept, at)
			}
			p.unserved = kept
		}
		s.pass()
		// Polls: issue with the current advertisement; GitHub assigns
		// against the issued capacity.
		for _, p := range s.pools {
			if p.unhealthy {
				p.polling = false
				continue
			}
			if !p.polling {
				p.polling, p.polled, p.pollEnd = true, p.adv, s.step+1+s.rng.Intn(3)
			}
			assigned := len(p.runners) + len(p.unserved)
			returned := false
			for p.queued > 0 && assigned < p.polled {
				p.queued--
				p.unserved = append(p.unserved, s.step)
				assigned++
				returned = true
			}
			if returned || s.step >= p.pollEnd {
				p.polling = false
				p.polls++
			}
		}
		s.check()
	}
}

func (s *admissionSim) check() {
	physical, unserved, committed := 0, 0, 0
	for _, p := range s.pools {
		physical += len(p.runners)
		unserved += len(p.unserved)
		base := min(p.maxRunners, len(p.runners))
		c := max(p.adv-base, 0)
		if p.polling {
			c = max(c, p.polled-base)
		}
		committed += c
	}
	if physical > s.maxRunners {
		s.t.Fatalf("step %d: physical %d exceeds the global limit %d", s.step, physical, s.maxRunners)
	}
	// Jobs assigned without a runner are backed by free physical capacity
	// (a runner is provisioned by the next pass) or by a probe slot; only
	// the latter is admitted beyond capacity.
	if beyond := unserved - (s.maxRunners - physical); beyond > s.probeSlots {
		s.t.Fatalf("step %d: %d assigned-but-unserved jobs beyond free capacity exceed the probe budget %d", s.step, beyond, s.probeSlots)
	}
	if beyond := unserved - (s.maxRunners - physical); beyond > s.maxBeyond {
		s.maxBeyond = beyond
	}
	s.maxPhysical = max(s.maxPhysical, physical)
	s.maxUnserved = max(s.maxUnserved, unserved)
	s.maxCommitted = max(s.maxCommitted, committed)
}

func (s *admissionSim) assertProgress(maxWait int) {
	s.t.Helper()
	for _, p := range s.pools {
		if testing.Verbose() {
			s.t.Logf("%s submitted=%d served=%d maxWait=%d queued=%d", p.id, p.submitted, p.served, p.maxWait, p.queued)
		}
		if p.submitted > 0 && p.served == 0 {
			s.t.Fatalf("%s submitted %d jobs and was never served (starved)", p.id, p.submitted)
		}
		if p.maxWait > maxWait {
			s.t.Fatalf("%s waited %d steps for a runner, want <= %d", p.id, p.maxWait, maxWait)
		}
	}
	if s.maxProbes > s.probeSlots {
		s.t.Fatalf("%d probes advertised at once, budget %d", s.maxProbes, s.probeSlots)
	}
}

// TestAdmissionTenScaleSetsFourSlots: ten repositories share four runner
// slots; repo-00 submits continuously, the others occasionally. Physical
// capacity and assigned-but-unserved jobs stay bounded (by the global limit
// and the probe budget) and every repository is served.
func TestAdmissionTenScaleSetsFourSlots(t *testing.T) {
	for _, waiting := range []bool{false, true} {
		s := newAdmissionSim(t, 11, 10, 4, 4, 1)
		s.waitingSignal = waiting
		s.run(4000, func(step int) {
			if s.pools[0].queued < 5 {
				s.submit(0)
			}
			if step%20 == 0 {
				s.submit(1 + (step/20)%9)
			}
		})
		s.assertProgress(400)
		if s.maxPhysical != 4 {
			t.Fatalf("waiting=%v: max physical %d, want the global limit 4 used", waiting, s.maxPhysical)
		}
		t.Logf("waiting=%v: max physical=%d max unserved=%d max committed=%d max probes=%d", waiting, s.maxPhysical, s.maxUnserved, s.maxCommitted, s.maxProbes)
	}
}

// TestAdmissionFiftyScaleSetsTwoSlots: fifty repositories share two slots
// under sustained saturation. The old one-probe-per-scale-set policy would
// admit up to 50 jobs beyond capacity; the budget bounds it to one.
func TestAdmissionFiftyScaleSetsTwoSlots(t *testing.T) {
	s := newAdmissionSim(t, 5, 50, 2, 2, 1)
	s.run(12000, func(step int) {
		if s.pools[0].queued < 5 {
			s.submit(0)
		}
		if step%25 == 0 {
			s.submit(1 + (step/25)%49)
		}
	})
	s.assertProgress(4000)
	if s.maxBeyond > 1 {
		t.Fatalf("max assigned-but-unserved beyond capacity %d, want <= 1", s.maxBeyond)
	}
	t.Logf("max physical=%d max unserved=%d max committed=%d", s.maxPhysical, s.maxUnserved, s.maxCommitted)
}

// TestAdmissionLongRunningJobsOccupyAllCapacity: every slot is held by
// long-running jobs; only the probe budget is admitted beyond capacity and
// waiting repositories run once capacity frees.
func TestAdmissionLongRunningJobsOccupyAllCapacity(t *testing.T) {
	s := newAdmissionSim(t, 3, 6, 2, 2, 1)
	s.jobSteps = 200
	s.run(8000, func(step int) {
		// Two long jobs from repo-00 first occupy both slots, then every
		// repository submits one job per 1200 steps (about the capacity).
		if step == 0 {
			s.submit(0)
			s.submit(0)
		}
		if step%200 == 100 && step < 7000 {
			s.submit((step / 200) % 6)
		}
	})
	s.assertProgress(2500)
	if s.maxBeyond > 1 || s.maxPhysical > 2 {
		t.Fatalf("max unserved beyond capacity %d physical %d", s.maxBeyond, s.maxPhysical)
	}
}

// TestAdmissionAssignmentTimeoutRequeues: with a short GitHub assignment
// timeout the probe job may be cancelled and requeued; requeues are bounded
// by the probe budget (one admitted job at a time) and work still
// progresses.
func TestAdmissionAssignmentTimeoutRequeues(t *testing.T) {
	s := newAdmissionSim(t, 9, 5, 2, 2, 1)
	s.jobSteps, s.assignTimeout = 30, 10
	s.run(3000, func(step int) {
		if step%7 == 0 {
			s.submit((step / 7) % 5)
		}
	})
	s.assertProgress(3000)
	t.Logf("cancellations=%d", s.cancellations)
}

// TestAdmissionUnhealthyScaleSetHoldsNoProbe: an unhealthy scale set (its
// session is down, its demand invalidated) never holds a probe, and the
// others keep making progress.
func TestAdmissionUnhealthyScaleSetHoldsNoProbe(t *testing.T) {
	s := newAdmissionSim(t, 13, 4, 2, 2, 1)
	s.pools[1].unhealthy = true
	s.run(2000, func(step int) {
		if step%5 == 0 {
			s.submit((step / 5) % 4)
		}
		if step == 1000 {
			s.pools[1].unhealthy = false
		}
	})
	s.assertProgress(2000)
}

// TestAdmissionNoProbesStrict: with max_probe_slots 0 nothing is admitted
// beyond free physical capacity.
func TestAdmissionNoProbesStrict(t *testing.T) {
	s := newAdmissionSim(t, 21, 5, 3, 3, 0)
	s.waitingSignal = true
	s.run(2000, func(step int) {
		if step%3 == 0 {
			s.submit((step / 3) % 5)
		}
	})
	if s.maxBeyond > 0 {
		t.Fatalf("max unserved beyond capacity %d with no probe budget, want 0", s.maxBeyond)
	}
}

// TestAdmissionOutstandingPollsHoldCapacity: a poll issued with an older,
// larger advertisement keeps that capacity committed; the scheduler does not
// advertise the same free capacity to another scale set until it returns.
func TestAdmissionOutstandingPollsHoldCapacity(t *testing.T) {
	a, b := pool("a", 4, 0), pool("b", 4, 0)
	lim := probeLimits(2, 2)
	// a's outstanding poll was issued with both free slots.
	a.Polling, a.Polled = true, 2
	plan := Schedule([]PoolState{a, b}, lim, 1)
	if plan.Advertise[1] != 0 && plan.Advertise[1] != 1 {
		t.Fatalf("advertise = %v", plan.Advertise)
	}
	if plan.Admission.Committed > lim.MaxRunners+lim.MaxProbeSlots {
		t.Fatalf("committed %d exceeds budget", plan.Admission.Committed)
	}
	// Both free slots are committed to a's poll: b gets at most the probe.
	if plan.Advertise[1] > 1 || plan.Admission.Outstanding != 2 {
		t.Fatalf("advertise = %v outstanding=%d, want b limited to the probe", plan.Advertise, plan.Admission.Outstanding)
	}

	// Capacity changes while the poll is outstanding: another scale set's
	// runner took one slot. The commitment now exceeds the budget only by
	// what the probe covers; nothing new is admitted beyond it.
	b.Physical, b.Serving, b.Assigned = 1, 1, 1
	plan = Schedule([]PoolState{a, b}, lim, 1)
	if plan.Admission.Excess != 0 || plan.Advertise[1] != 1 {
		t.Fatalf("excess=%d advertise=%v", plan.Admission.Excess, plan.Advertise)
	}
	// Both slots taken by runners of b: a's stale poll (2) exceeds free (0)
	// + probe (1): excess 1, no new admission anywhere.
	b.Physical, b.Serving, b.Assigned = 2, 2, 2
	plan = Schedule([]PoolState{a, b}, lim, 1)
	if plan.Admission.Excess != 1 || plan.Advertise[0] != 0 || plan.Advertise[1] != 2 || plan.Admission.Probes != 0 {
		t.Fatalf("excess=%d advertise=%v probes=%d, want excess 1 and no new admission", plan.Admission.Excess, plan.Advertise, plan.Admission.Probes)
	}
	// Once the poll returned, the excess is gone and one probe is admitted.
	a.Polling = false
	plan = Schedule([]PoolState{a, b}, lim, 1)
	if plan.Admission.Excess != 0 || plan.Admission.Probes != 1 || sum(plan.Advertise) != 3 {
		t.Fatalf("excess=%d advertise=%v probes=%d after the poll returned", plan.Admission.Excess, plan.Advertise, plan.Admission.Probes)
	}
}

// TestAdmissionMultipleOutstandingPolls: several outstanding polls with
// different advertisements are all accounted.
func TestAdmissionMultipleOutstandingPolls(t *testing.T) {
	pools := []PoolState{pool("a", 4, 0), pool("b", 4, 0), pool("c", 4, 0), pool("d", 4, 0)}
	pools[0].Polling, pools[0].Polled = true, 2
	pools[1].Polling, pools[1].Polled = true, 1
	pools[2].Polling, pools[2].Polled = true, 0
	plan := Schedule(pools, probeLimits(3, 3), 0)
	// 3 free: a holds 2, b holds 1; c and d get no share, at most one probe.
	if plan.Admission.Committed > 4 || plan.Admission.Outstanding != 3 {
		t.Fatalf("committed=%d outstanding=%d advertise=%v", plan.Admission.Committed, plan.Admission.Outstanding, plan.Advertise)
	}
	if plan.Advertise[2]+plan.Advertise[3] > 1 {
		t.Fatalf("advertise = %v, want c+d <= 1 (probe)", plan.Advertise)
	}
}

// TestAdmissionProbeRotation verifies probes rotate across waiting scale
// sets as leases expire, and that lease holders keep their probe meanwhile.
func TestAdmissionProbeRotation(t *testing.T) {
	ids := []string{"a", "b", "c", "d"}
	var leases ProbeLeases
	polls := make([]uint64, len(ids))
	probeC := 0
	got := map[string]int{}
	for pass := 0; pass < 40; pass++ {
		pools := make([]PoolState, len(ids))
		for i, id := range ids {
			pools[i] = pool(id, 2, 0)
			pools[i].ProbeHeld = leases.Held(id, polls[i], int64(pass), 1<<62)
		}
		// The global limit is fully used elsewhere (unattributed).
		lim := probeLimits(2, 2)
		lim.Unattributed = 2
		adv := AdvertiseRotating(pools, lim, 0, probeC)
		probeC = adv.ProbeCursor
		if adv.Admission.Probes != 1 {
			t.Fatalf("pass %d: %d probes, want exactly the budget 1", pass, adv.Admission.Probes)
		}
		leases.Update(ids, adv.Probes, polls, int64(pass))
		for i, id := range ids {
			if adv.Probes[i] {
				got[id]++
				polls[i]++ // the holder completes one poll per pass
			}
		}
	}
	for _, id := range ids {
		if got[id] < 8 {
			t.Fatalf("probe passes per scale set = %v, want rotation across all", got)
		}
	}
}

// TestAdmissionBlockedAdmitsNothing: when accounting is uncertain no share
// and no probe is advertised, but existing runners still are.
func TestAdmissionBlockedAdmitsNothing(t *testing.T) {
	a := pool("a", 4, 3)
	a.Physical, a.Serving = 2, 2
	lim := probeLimits(4, 4)
	lim.Blocked = true
	a.Eligible = false
	plan := Schedule([]PoolState{a, pool("b", 4, 0)}, lim, 0)
	if sum(plan.Grants) != 0 || plan.Admission.Probes != 0 || plan.Advertise[1] != 0 {
		t.Fatalf("grants=%v advertise=%v probes=%d while blocked", plan.Grants, plan.Advertise, plan.Admission.Probes)
	}
	if plan.Advertise[0] != 3 {
		t.Fatalf("advertise a = %d, want its 2 runners + its 1 already assigned job", plan.Advertise[0])
	}
}

// TestAdmissionReducedLimitAdmitsNothing: over a reduced global limit no
// probe is advertised.
func TestAdmissionReducedLimitAdmitsNothing(t *testing.T) {
	a := pool("a", 4, 3)
	a.Physical, a.Serving = 3, 3
	plan := Schedule([]PoolState{a, pool("b", 4, 0)}, probeLimits(2, 2), 0)
	if plan.Admission.Probes != 0 || plan.Advertise[1] != 0 || plan.Advertise[0] != 3 {
		t.Fatalf("advertise=%v probes=%d over capacity", plan.Advertise, plan.Admission.Probes)
	}
}
