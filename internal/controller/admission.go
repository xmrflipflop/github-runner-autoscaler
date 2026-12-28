package controller

import "sync"

// admissionCoordinator makes job admission atomic across scale sets.
//
// Admission is committed concurrently in two places: the event loop's
// scheduling pass (snapshot of every scale set's poll commitments -> global
// advertisement plan -> new advertisements) and each scale set's listener
// goroutine, which issues long polls carrying the scale set's current
// advertisement (beginPoll). Per-scale-set mutexes alone let a listener
// start a poll with its PREVIOUS advertisement between a pass's snapshot
// and the update of that scale set, while the pass hands the same capacity
// to another scale set: the capacity would be committed twice.
//
// The coordinator serialises every change of poll commitments (poll
// creation, completion and delivery, message processing, session
// replacement) with the pass's snapshot-plan-apply step. A pass therefore
// sees every poll that can carry an advertisement, and no poll can carry an
// advertisement the pass is replacing. Capacity granted outside that step
// (provisioning, which makes network calls) treats each scale set's
// standing advertisement as committed (reconcile.PoolState.Advertised).
//
// The coordinator guards in-memory bookkeeping only and is never held
// across a network call (the long poll itself, GitHub or Docker
// operations): sessions stay independent, and a poll waits at most for one
// pass's in-memory computation.
//
// Lock order: the coordinator before Controller.mu, Manager.mu and the
// trackers' locks.
type admissionCoordinator struct {
	mu sync.Mutex

	// Test hooks, nil in production and set before any goroutine uses the
	// coordinator. contended runs when a commitment change must wait for a
	// pass in progress; planned runs inside a pass right after its
	// snapshot was taken, with the coordinator held.
	contended func()
	planned   func()
}

func (a *admissionCoordinator) lock() {
	if a.mu.TryLock() {
		return
	}
	if a.contended != nil {
		a.contended()
	}
	a.mu.Lock()
}

func (a *admissionCoordinator) unlock() { a.mu.Unlock() }
