package controller

import (
	"context"
	"testing"

	"github.com/actions/scaleset"
	"github.com/docker/docker/api/types/container"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/docker"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/reconcile"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/state"
)

// Regression tests for defects found by the independent review of the
// remediation.

// TestUntrackedContainerCountedOnce: an untracked container counts once
// (in its scale set's physical count), not again as global-only.
func TestUntrackedContainerCountedOnce(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(3, 3), testScaleSet("repo-a", 3), testScaleSet("repo-b", 3))
	a := m.pools[0]
	if err := a.tracker.Recover(runnerX, "cid-x1", reconcile.PhaseRunning, nowMinus(0)); err != nil {
		t.Fatal(err)
	}
	fakes[0].listResult = []container.Summary{
		{ID: "cid-x1", State: stateRunning, Labels: labelsFor("repo-a", runnerX)},
		{ID: "cid-x2", State: stateRunning, Labels: labelsFor("repo-a", runnerX)},
	}
	demand(m.pools[1], 1)
	m.tick(context.Background())
	if got := fakes[1].createdCount(); got != 1 {
		t.Fatalf("repo-b created %d, want 1 (3 - 2 existing containers)", got)
	}
}

// TestReplacedRemoteAfterRestartDrains: after a restart the recorded remote
// ID differs from the resolved one while pending deregistrations remain.
// The leftovers are deregistered against the recorded (replaced) ID, so the
// scale set drains and then adopts the replacement instead of wedging.
func TestReplacedRemoteAfterRestartDrains(t *testing.T) {
	m, _ := newTestManager(t, testConfig(2, 2), testScaleSet("repo-a", 2))
	a := m.pools[0]
	a.scaleSetID = 0
	m.inventoryOK = false
	m.store.SetIdentity("repo-a", state.Identity{GitHubURL: a.ss.Scope.Key(), Name: a.ss.Name, RemoteID: 5})
	m.store.ScaleSet("repo-a").AddPendingDeregistration(runnerGone)
	reg := &fakeRegistry{def: absent}
	a.SetRunnerRegistry(reg)
	if err := m.recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	rs := &scaleset.RunnerScaleSet{ID: 9, Name: testScaleSetName}
	if err := a.resolve(context.Background(), rs); err == nil {
		t.Fatal("replacement adopted while a pending deregistration of the original remains")
	}
	m.tick(context.Background())
	if got := reg.deregs(); len(got) != 1 || got[0] != runnerGone {
		t.Fatalf("deregistered %v, want the leftover deregistered against the replaced scale set", got)
	}
	if err := a.resolve(context.Background(), rs); err != nil {
		t.Fatalf("drained scale set did not adopt the replacement: %v", err)
	}
}

// TestQuarantinedScaleSetAdmitsNothing: a scale set blocked by a
// quarantined container advertises only its existing runners.
func TestQuarantinedScaleSetAdmitsNothing(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(4, 4), testScaleSet("repo-a", 4), testScaleSet("repo-b", 4))
	for i, c := range m.pools {
		fakes[i].strict = &docker.Owner{LocalID: c.ss.ID, GitHubURL: c.ss.Scope.Key(), Name: c.ss.Name}
		fakes[i].resolvedID = 1
	}
	a := m.pools[0]
	bad := without(fullLabels(a, "runner-bad", 1), docker.LabelGitHubURL)
	m.daemon.(*fakeDaemon).extra = []container.Summary{{ID: cidBad, State: stateRunning, Labels: bad}}
	demand(a, 0)
	demand(m.pools[1], 0)
	m.tick(context.Background())
	if got := a.Advertised(); got != 0 {
		t.Fatalf("quarantine-blocked scale set advertises %d, want 0", got)
	}
	if got := m.pools[1].Advertised(); got != 3 {
		t.Fatalf("repo-b advertises %d, want the 3 free slots", got)
	}
}

// TestDeliveredPollStaysCommittedUntilProcessed: a poll that returned a
// message keeps its capacity committed until the event loop processed the
// message, so a pass in between cannot advertise that capacity elsewhere.
func TestDeliveredPollStaysCommittedUntilProcessed(t *testing.T) {
	m, _ := newTestManager(t, testConfig(2, 2), testScaleSet("repo-a", 2), testScaleSet("repo-b", 2))
	m.cfg.Global.MaxProbeSlots = 0
	a, b := m.pools[0], m.pools[1]
	demand(a, 0)
	demand(b, 0)
	gen := a.setSession(newFakeSession(nil))
	demand(a, 0)
	msg := &scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2}}
	fs := newFakeSession(func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) { return msg, nil })
	obs := &observedSession{Client: fs, ctrl: a, gen: gen}
	a.setAdvertised(2)
	if _, err := obs.GetMessage(context.Background(), 0, 0); err != nil {
		t.Fatal(err)
	}
	if polling, _, _ := a.pollState(); !polling {
		t.Fatal("delivered poll released before its message was processed")
	}
	// Another scale set's pass before the message is processed.
	if err := m.schedule(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := b.Advertised(); got != 0 {
		t.Fatalf("repo-b advertised %d of the capacity repo-a's delivered poll still holds", got)
	}
	if err := a.handleMessageGen(context.Background(), gen, msg); err != nil {
		t.Fatal(err)
	}
	if polling, _, _ := a.pollState(); polling {
		t.Fatal("commitment not released after processing")
	}
}

// TestEndedSessionDemandInvalidatedAtOnce: when the listener returns, the
// scale set's demand is invalid immediately (before the session is closed
// and marked down).
func TestEndedSessionDemandInvalidatedAtOnce(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(2, 2), testScaleSet("repo-a", 2))
	a := m.pools[0]
	a.setSession(newFakeSession(nil))
	demand(a, 2)
	a.setSession(nil) // listener returned; Close still pending
	m.tick(context.Background())
	if fakes[0].createdCount() != 0 || a.statistics() != nil {
		t.Fatal("ended session's demand used")
	}
}

// TestWarmPoolReplacedWhileSessionPolls mirrors live E2E
// TestStaleRunnerRecovery: a single scale set with min_idle_runners 1 whose
// idle session advertises the free slot in an outstanding poll must still
// provision its warm runner (its own poll commitment must not block it).
func TestWarmPoolReplacedWhileSessionPolls(t *testing.T) {
	c, fake := testController(t)
	c.ss.MinIdleRunners = 1
	fake.live = true
	c.setSession(newFakeSession(nil))
	demand(c, 0)
	c.setAdvertised(1)
	c.beginPoll() // the idle long poll holds the free share
	c.mgr.tick(context.Background())
	if fake.createdCount() != 1 {
		t.Fatalf("created %d warm runners while the session polls, want 1", fake.createdCount())
	}
}
