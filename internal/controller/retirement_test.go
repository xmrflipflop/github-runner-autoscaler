package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/docker/docker/api/types/container"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/reconcile"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/state"
)

// --- Idle retirement revalidation (stale job state) ------------------------

// idleRunner provisions one runner that GitHub reports online and idle and
// returns its name, container ID and the registry fake.
func idleRunner(t *testing.T, c *Controller, fake *fakeProvisioner) (string, string, *fakeRegistry) {
	t.Helper()
	reg := &fakeRegistry{def: onlineIdle}
	c.SetRunnerRegistry(reg)
	name, id := provisionOne(t, c, fake)
	if r, _ := c.tracker.Get(name); r.Phase != reconcile.PhaseIdle {
		t.Fatalf("phase = %s, want idle", r.Phase)
	}
	c.retireChecks = map[string]time.Time{}
	return name, id, reg
}

// retirementTriggers are the three paths that retire an idle runner.
var retirementTriggers = []struct {
	name string
	fire func(t *testing.T, c *Controller, name string)
}{
	{"idle timeout", func(t *testing.T, c *Controller, name string) {
		c.tracker.AgeStart(name, c.ss.IdleTimeout+time.Minute)
		c.reapExpired(context.Background())
	}},
	{"maximum lifetime", func(t *testing.T, c *Controller, name string) {
		c.tracker.AgeCreated(name, c.ss.MaxLifetime+time.Minute)
		c.reapExpired(context.Background())
	}},
	{"surplus capacity", func(t *testing.T, c *Controller, _ string) {
		if err := c.scaleTo(context.Background(), 0); err != nil {
			t.Fatal(err)
		}
	}},
}

// TestRetirementPreservesBusyRunnerWithDelayedJobStarted is the regression
// test for retiring an idle runner on stale local state: GitHub assigned a
// job and the runner is executing it, but the JobStarted message has not
// been delivered yet. Every retirement path must revalidate GitHub's status
// first, find the runner busy, track it as running and preserve it. The
// delayed JobStarted then records the job and the completion removes the
// runner without deregistering it (the ephemeral runner does that itself).
func TestRetirementPreservesBusyRunnerWithDelayedJobStarted(t *testing.T) {
	for _, trig := range retirementTriggers {
		t.Run(trig.name, func(t *testing.T) {
			c, fake := testController(t)
			name, id, reg := idleRunner(t, c, fake)

			reg.set(name, onlineBusy) // job running, JobStarted still in flight
			trig.fire(t, c, name)
			if len(fake.removed) != 0 || reg.deregCalls != 0 {
				t.Fatalf("busy runner retired on stale idle state: removed=%v deregistration attempts=%d",
					fake.removed, reg.deregCalls)
			}
			r, _ := c.tracker.Get(name)
			if r.Phase != reconcile.PhaseRunning {
				t.Fatalf("phase = %s, want running (GitHub reports busy)", r.Phase)
			}
			if rec := storedPhase(c, name); rec != state.PhaseRunning {
				t.Fatalf("persisted phase = %s, want running", rec)
			}

			// The delayed JobStarted arrives: idempotent, records the job.
			ctx := context.Background()
			if err := c.handleMessage(ctx, &scaleset.RunnerScaleSetMessage{
				MessageID:          5,
				JobStartedMessages: []*scaleset.JobStarted{{RunnerName: name, JobID: testJobID}},
			}); err != nil {
				t.Fatal(err)
			}
			if r, _ := c.tracker.Get(name); r.Phase != reconcile.PhaseRunning || r.JobID != testJobID {
				t.Fatalf("after delayed JobStarted: %+v", r)
			}
			// Timers and scale-down still never touch it.
			c.retireChecks = map[string]time.Time{}
			trig.fire(t, c, name)
			if len(fake.removed) != 0 {
				t.Fatalf("running runner removed: %v", fake.removed)
			}

			if err := c.handleMessage(ctx, &scaleset.RunnerScaleSetMessage{
				MessageID:            6,
				JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: name, JobID: testJobID, Result: testResultOK}},
			}); err != nil {
				t.Fatal(err)
			}
			if len(fake.removed) != 1 || fake.removed[0] != id {
				t.Fatalf("removed = %v, want [%s] after completion", fake.removed, id)
			}
			if reg.deregCalls != 0 {
				t.Fatalf("a completed runner must not be deregistered by the controller (%d attempts)", reg.deregCalls)
			}
		})
	}
}

// TestRetirementWithdrawalRefusedWhileJobAssigned covers the remote
// assignment race: GitHub's status still reports the runner idle (the
// assignment is not visible yet), but the Actions service refuses to
// deregister it because a job is now assigned (JobStillRunningException).
// The container must not be removed and the runner is tracked as running.
func TestRetirementWithdrawalRefusedWhileJobAssigned(t *testing.T) {
	for _, trig := range retirementTriggers {
		t.Run(trig.name, func(t *testing.T) {
			c, fake := testController(t)
			name, _, reg := idleRunner(t, c, fake)
			reg.mu.Lock()
			reg.deregBusy = true
			reg.mu.Unlock()

			trig.fire(t, c, name)
			if len(fake.removed) != 0 {
				t.Fatalf("container removed although GitHub refused the withdrawal: %v", fake.removed)
			}
			if r, _ := c.tracker.Get(name); r.Phase != reconcile.PhaseRunning {
				t.Fatalf("phase = %s, want running", r.Phase)
			}
			if _, pending := c.pendingDeregister[name]; pending {
				t.Fatal("a busy runner must not be queued for deregistration")
			}
		})
	}
}

// TestRetirementPreservesRunnerWhenStateUncertain verifies that a failed
// status lookup or a failed withdrawal preserves the idle runner and that a
// later pass retires it once GitHub confirms it.
func TestRetirementPreservesRunnerWhenStateUncertain(t *testing.T) {
	for _, trig := range retirementTriggers {
		t.Run(trig.name+"/status lookup fails", func(t *testing.T) {
			c, fake := testController(t)
			name, id, reg := idleRunner(t, c, fake)
			reg.mu.Lock()
			reg.err = errors.New("github api unavailable")
			reg.mu.Unlock()
			trig.fire(t, c, name)
			if len(fake.removed) != 0 || reg.deregCalls != 0 {
				t.Fatalf("retired without a successful status lookup: removed=%v", fake.removed)
			}
			if r, _ := c.tracker.Get(name); r.Phase != reconcile.PhaseIdle {
				t.Fatalf("phase = %s, want idle (nothing inferred)", r.Phase)
			}

			// Throttled: an immediate second pass does not call GitHub again.
			calls := reg.calls
			trig.fire(t, c, name)
			if reg.calls != calls {
				t.Fatal("retirement attempts must be throttled per runner")
			}

			reg.mu.Lock()
			reg.err = nil
			reg.mu.Unlock()
			c.retireChecks = map[string]time.Time{}
			trig.fire(t, c, name)
			if len(fake.removed) != 1 || fake.removed[0] != id {
				t.Fatalf("removed = %v, want [%s] once GitHub confirms idle", fake.removed, id)
			}
		})
		t.Run(trig.name+"/withdrawal fails", func(t *testing.T) {
			c, fake := testController(t)
			name, _, reg := idleRunner(t, c, fake)
			reg.mu.Lock()
			reg.deregErr = errors.New("github api unavailable")
			reg.mu.Unlock()
			trig.fire(t, c, name)
			if len(fake.removed) != 0 {
				t.Fatalf("container removed before the runner was withdrawn: %v", fake.removed)
			}
			if r, _ := c.tracker.Get(name); r.Phase != reconcile.PhaseIdle {
				t.Fatalf("phase = %s, want idle", r.Phase)
			}
		})
	}
}

// TestRetirementWithdrawsBeforeRemoval verifies the order of a successful
// retirement: the identity is deregistered (withdrawn from scheduling)
// while the container still exists, the container is removed afterwards,
// and the identity is not deregistered a second time.
func TestRetirementWithdrawsBeforeRemoval(t *testing.T) {
	for _, trig := range retirementTriggers {
		t.Run(trig.name, func(t *testing.T) {
			c, fake := testController(t)
			name, id, reg := idleRunner(t, c, fake)
			reg.onDereg = func(string) {
				if fake.removedCount() != 0 {
					t.Error("container removed before the runner was withdrawn from scheduling")
				}
			}
			trig.fire(t, c, name)
			if len(fake.removed) != 1 || fake.removed[0] != id {
				t.Fatalf("removed = %v, want [%s]", fake.removed, id)
			}
			if got := reg.deregs(); len(got) != 1 || got[0] != name {
				t.Fatalf("deregistered = %v, want [%s] exactly once", got, name)
			}
			if _, pending := c.pendingDeregister[name]; pending {
				t.Fatal("a withdrawn identity must not be queued again")
			}
		})
	}
}

// TestRetirementWithoutStatusSourcePreserves verifies that an idle runner
// is never retired when GitHub's status cannot be consulted at all.
func TestRetirementWithoutStatusSourcePreserves(t *testing.T) {
	c, fake := testController(t)
	name, _, _ := idleRunner(t, c, fake)
	c.SetRunnerRegistry(nil)
	for _, trig := range retirementTriggers {
		trig.fire(t, c, name)
	}
	if len(fake.removed) != 0 {
		t.Fatalf("idle runner retired without a status source: %v", fake.removed)
	}
}

func storedPhase(c *Controller, name string) state.Phase {
	for _, rec := range c.store.Runners() {
		if rec.Name == name {
			return rec.Phase
		}
	}
	return ""
}

// --- Consolidated identity cleanup -----------------------------------------

// TestExternallyDeletedContainerDeregisters verifies that a tracked runner
// whose container was deleted outside the controller is released and its
// identity deregistered (scoped to this scale set).
func TestExternallyDeletedContainerDeregisters(t *testing.T) {
	c, fake := testController(t)
	reg := &fakeRegistry{def: onlineIdle}
	c.SetRunnerRegistry(reg)
	name, _ := provisionOne(t, c, fake)
	fake.listResult = nil // deleted externally
	if err := reconcileFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.tracker.Get(name); ok {
		t.Fatal("record of a vanished container must be released")
	}
	if got := reg.deregs(); len(got) != 1 || got[0] != name {
		t.Fatalf("deregistered = %v, want [%s]", got, name)
	}
}

// TestExternallyDeletedCompletedRunnerIsNotDeregistered verifies that a
// runner whose job completion was reported is not deregistered when its
// container vanishes (the ephemeral runner deregisters itself).
func TestExternallyDeletedCompletedRunnerIsNotDeregistered(t *testing.T) {
	c, fake := testController(t)
	reg := &fakeRegistry{def: onlineIdle}
	c.SetRunnerRegistry(reg)
	name, _ := provisionOne(t, c, fake)
	fake.removeErr = errors.New("daemon busy") // completion cleanup fails, record stays cleaning
	if err := c.handleMessage(context.Background(), &scaleset.RunnerScaleSetMessage{
		MessageID:            2,
		JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: name, JobID: testJobID, Result: testResultOK}},
	}); err != nil {
		t.Fatal(err)
	}
	fake.listResult = nil
	if err := reconcileFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	if reg.deregCalls != 0 {
		t.Fatalf("completed runner deregistered (%d attempts)", reg.deregCalls)
	}
}

// TestRecoveryReleasesIdentitiesOfMissingAndExitedContainers verifies that
// startup recovery deregisters the identities of runners whose container is
// missing (persisted record without a container) and of exited containers it
// removes (persisted or only discovered through labels).
func TestRecoveryReleasesIdentitiesOfMissingAndExitedContainers(t *testing.T) {
	c, fake := testController(t)
	reg := &fakeRegistry{def: absent}
	c.SetRunnerRegistry(reg)
	c.store.Upsert(state.RunnerRecord{Name: "runner-missing", ContainerID: "cid-missing", Phase: state.PhaseIdle})
	c.store.Upsert(state.RunnerRecord{Name: "runner-exited", ContainerID: "cid-exited", Phase: state.PhaseIdle})
	fake.listResult = []container.Summary{
		{ID: "cid-exited", State: testStateExited, Labels: managedLabels("runner-exited")},
		{ID: "cid-orphan", State: testStateExited, Labels: managedLabels("runner-orphan")},
		{ID: "cid-nolabel", State: testStateExited, Labels: map[string]string{testLabelManaged: testTrue, testLabelInst: testInstance}},
	}
	if err := recoverFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fake.removed) != 3 {
		t.Fatalf("removed = %v, want the three exited containers", fake.removed)
	}
	got := map[string]bool{}
	for _, n := range reg.deregs() {
		got[n] = true
	}
	for _, want := range []string{"runner-missing", "runner-exited", "runner-orphan"} {
		if !got[want] {
			t.Fatalf("deregistered = %v, missing %s", reg.deregs(), want)
		}
	}
	if len(got) != 3 {
		t.Fatalf("deregistered = %v: a container without a runner-name label has no identity", reg.deregs())
	}
}

// TestReconcileReleasesIdentityOfUntrackedExitedContainer verifies the
// periodic-reconciliation counterpart for an exited managed container that
// no record covers.
func TestReconcileReleasesIdentityOfUntrackedExitedContainer(t *testing.T) {
	c, fake := testController(t)
	reg := &fakeRegistry{def: absent}
	c.SetRunnerRegistry(reg)
	fake.listResult = []container.Summary{{ID: cidX, State: testStateExited, Labels: managedLabels(runnerX)}}
	if err := reconcileFromDocker(c, context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := reg.deregs(); len(got) != 1 || got[0] != runnerX {
		t.Fatalf("deregistered = %v, want [runner-x]", got)
	}
}

// TestRestartResumesPendingDeregistration verifies that a deregistration
// still pending when the controller stops is persisted and completed by the
// next controller incarnation, still scoped by ownership.
func TestRestartResumesPendingDeregistration(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	c1, fake1 := testController(t)
	store1, err := state.Open(dir, testInstance)
	if err != nil {
		t.Fatal(err)
	}
	useStore(c1, store1)
	reg1 := &fakeRegistry{def: onlineIdle, deregErr: errors.New("github api unavailable")}
	c1.SetRunnerRegistry(reg1)
	name, id := provisionOne(t, c1, fake1)
	fake1.listResult = []container.Summary{{ID: id, State: testStateExited, Labels: managedLabels(name)}}
	if err := reconcileFromDocker(c1, ctx); err != nil {
		t.Fatal(err)
	}
	if _, pending := c1.pendingDeregister[name]; !pending {
		t.Fatal("deregistration must be pending after the failed attempt")
	}
	// Controller stops: the event loop is gone, state is flushed.
	c1.mgr.beginShutdown()
	c1.drain(ctx)
	if err := c1.store.Flush(); err != nil {
		t.Fatal(err)
	}

	// Next incarnation on the same state directory.
	c2, fake2 := testController(t)
	store2, err := state.Open(dir, testInstance)
	if err != nil {
		t.Fatal(err)
	}
	useStore(c2, store2)
	reg2 := &fakeRegistry{def: absent}
	c2.SetRunnerRegistry(reg2)
	fake2.listResult = nil
	if err := recoverFromDocker(c2, ctx); err != nil {
		t.Fatal(err)
	}
	if _, pending := c2.pendingDeregister[name]; !pending {
		t.Fatalf("pending deregistration not resumed after restart: %v", c2.store.PendingDeregistrations())
	}
	c2.mgr.tick(ctx)
	if got := reg2.deregs(); len(got) != 1 || got[0] != name {
		t.Fatalf("deregistered after restart = %v, want [%s]", got, name)
	}
	if got := c2.store.PendingDeregistrations(); len(got) != 0 {
		t.Fatalf("persisted pending list = %v, want empty", got)
	}
	reloaded, _ := state.Open(dir, testInstance)
	if got := reloaded.ScaleSet(config.LegacyScaleSetID).PendingDeregistrations(); len(got) != 0 {
		t.Fatalf("state file still lists pending deregistrations: %v", got)
	}

	// Ownership is still enforced on the resumed attempt.
	c3, _ := testController(t)
	store3, _ := state.Open(t.TempDir(), testInstance)
	store3.ScaleSet(config.LegacyScaleSetID).AddPendingDeregistration("runner-foreign")
	useStore(c3, store3)
	reg3 := &fakeRegistry{def: absent, notOwned: true}
	c3.SetRunnerRegistry(reg3)
	if err := recoverFromDocker(c3, ctx); err != nil {
		t.Fatal(err)
	}
	c3.mgr.tick(ctx)
	if len(reg3.deregs()) != 0 || len(c3.store.PendingDeregistrations()) != 0 {
		t.Fatalf("foreign identity: deregistered=%v pending=%v, want none and dropped",
			reg3.deregs(), c3.store.PendingDeregistrations())
	}
}
