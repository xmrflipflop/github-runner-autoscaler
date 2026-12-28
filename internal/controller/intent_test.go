package controller

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/actions/scaleset"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/state"
)

// --- Ambiguous JIT configuration failures ----------------------------------

// TestJITFailureReleasesPossiblyCreatedIdentity verifies that a failed JIT
// configuration request releases the identity GitHub may have created before
// the request failed (timeout, lost response). No container exists, so the
// runner holds no capacity; the release is retried when GitHub is down.
func TestJITFailureReleasesPossiblyCreatedIdentity(t *testing.T) {
	ctx := context.Background()
	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}

	t.Run("identity released", func(t *testing.T) {
		c, fake := testController(t)
		reg := &fakeRegistry{def: offline}
		c.SetRunnerRegistry(reg)
		c.SetJITProvider(&flakyJIT{failures: 1})
		if err := c.handleMessage(ctx, msg); err != nil {
			t.Fatal(err)
		}
		if fake.createdCount() != 0 || c.tracker.Physical() != 0 {
			t.Fatalf("created=%d physical=%d, want no container and no capacity", fake.createdCount(), c.tracker.Physical())
		}
		if got := reg.deregs(); len(got) != 1 {
			t.Fatalf("deregistered = %v, want the identity of the failed runner", got)
		}
		if got := c.store.PendingDeregistrations(); len(got) != 0 {
			t.Fatalf("pending = %v, want none after a successful release", got)
		}
	})

	t.Run("release retried while GitHub is unavailable", func(t *testing.T) {
		c, _ := testController(t)
		reg := &fakeRegistry{def: offline, deregErr: errors.New("github api unavailable")}
		c.SetRunnerRegistry(reg)
		c.SetJITProvider(&flakyJIT{failures: 1})
		if err := c.handleMessage(ctx, msg); err != nil {
			t.Fatal(err)
		}
		if got := c.store.PendingDeregistrations(); len(got) != 1 {
			t.Fatalf("pending = %v, want the failed runner kept for retry", got)
		}
	})
}

// --- Durable intents before side effects -----------------------------------

// intentJIT asserts, when GitHub is asked for a JIT configuration, that the
// provisioning record is already on disk.
type intentJIT struct {
	t     *testing.T
	dir   string
	calls int
}

func (j *intentJIT) GenerateJITConfig(_ context.Context, _ int, name string) (string, error) {
	j.calls++
	if got := diskPhase(j.t, j.dir, name); got != state.PhaseProvisioning {
		j.t.Errorf("phase on disk before JIT request = %q, want provisioning", got)
	}
	return "jit-config-for-" + name, nil
}

// intentProvisioner asserts, before a container is removed, that the
// cleaning record is already on disk.
type intentProvisioner struct {
	*fakeProvisioner
	t   *testing.T
	dir string
}

func (p *intentProvisioner) Remove(ctx context.Context, containerID string) error {
	for _, rec := range diskRunners(p.t, p.dir) {
		if rec.ContainerID == containerID && rec.Phase != state.PhaseCleaning {
			p.t.Errorf("phase on disk before removal = %q, want cleaning", rec.Phase)
		}
	}
	return p.fakeProvisioner.Remove(ctx, containerID)
}

// intentRegistry asserts, before an identity is deregistered after its
// container is gone, that the pending deregistration is already on disk.
type intentRegistry struct {
	*fakeRegistry
	t   *testing.T
	dir string
}

func (r *intentRegistry) DeregisterRunner(ctx context.Context, name string, scaleSetID int) (bool, error) {
	reloaded, err := state.Open(r.dir, testInstance)
	if err != nil {
		r.t.Fatal(err)
	}
	pending := false
	for _, n := range reloaded.ScaleSet(config.LegacyScaleSetID).PendingDeregistrations() {
		pending = pending || n == name
	}
	if !pending {
		r.t.Errorf("pending deregistration of %s not on disk before the GitHub call", name)
	}
	return r.fakeRegistry.DeregisterRunner(ctx, name, scaleSetID)
}

func diskRunners(t *testing.T, dir string) []state.RunnerRecord {
	t.Helper()
	reloaded, err := state.Open(dir, testInstance)
	if err != nil {
		t.Fatal(err)
	}
	return reloaded.ScaleSet(config.LegacyScaleSetID).Runners()
}

func diskPhase(t *testing.T, dir, name string) state.Phase {
	t.Helper()
	for _, rec := range diskRunners(t, dir) {
		if rec.Name == name {
			return rec.Phase
		}
	}
	return ""
}

// TestIntentsFlushedBeforeSideEffects verifies that provisioning and cleanup
// intents reach the state file before the GitHub or Docker call they
// announce, so a crash during the call leaves a record recover() acts on.
func TestIntentsFlushedBeforeSideEffects(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	c, fake := testController(t)
	store, err := state.Open(dir, testInstance)
	if err != nil {
		t.Fatal(err)
	}
	useStore(c, store)
	jit := &intentJIT{t: t, dir: dir}
	c.SetJITProvider(jit)
	c.provision = &intentProvisioner{fakeProvisioner: fake, t: t, dir: dir}
	reg := &intentRegistry{fakeRegistry: &fakeRegistry{def: offline}, t: t, dir: dir}
	c.SetRunnerRegistry(reg)

	name, _ := provisionOne(t, c, fake)
	if jit.calls != 1 {
		t.Fatalf("JIT calls = %d, want 1", jit.calls)
	}
	// The runner never connects; removing it releases its identity.
	if !c.attemptRemoval(ctx, name) {
		t.Fatal("removal not confirmed")
	}
	if got := reg.deregs(); len(got) != 1 || got[0] != name {
		t.Fatalf("deregistered = %v, want [%s]", got, name)
	}
}

// TestProvisioningFailsClosedWithoutDurableIntent verifies that no identity
// or container is created when the provisioning intent cannot be written.
func TestProvisioningFailsClosedWithoutDurableIntent(t *testing.T) {
	dir := t.TempDir()
	c, fake := testController(t)
	store, err := state.Open(dir, testInstance)
	if err != nil {
		t.Fatal(err)
	}
	useStore(c, store)
	jit := &intentJIT{t: t, dir: dir}
	c.SetJITProvider(jit)
	if err := os.RemoveAll(dir); err != nil { // state directory lost
		t.Fatal(err)
	}

	err = c.handleMessage(context.Background(), &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	})
	if err == nil {
		t.Fatal("expected an error when the provisioning intent cannot be persisted")
	}
	if jit.calls != 0 || fake.createdCount() != 0 {
		t.Fatalf("JIT calls=%d created=%d, want no side effects", jit.calls, fake.createdCount())
	}
	if c.tracker.Physical() != 0 || len(c.store.Runners()) != 0 {
		t.Fatalf("physical=%d records=%v, want the intent dropped", c.tracker.Physical(), c.store.Runners())
	}
}

// crashJIT simulates the controller dying after GitHub created the identity:
// a second incarnation recovers from the state file as it is at that moment.
type crashJIT struct {
	t        *testing.T
	dir      string
	reg      *fakeRegistry
	held     int      // physical capacity held by the restarted controller
	early    []string // identities released before the hold elapsed
	released []string
}

func (j *crashJIT) GenerateJITConfig(ctx context.Context, _ int, name string) (string, error) {
	c2, _ := testController(j.t)
	store, err := state.Open(j.dir, testInstance)
	if err != nil {
		j.t.Fatal(err)
	}
	useStore(c2, store)
	c2.SetRunnerRegistry(j.reg)
	if err := recoverFromDocker(c2, ctx); err != nil {
		j.t.Fatal(err)
	}
	// The intent's container creation may still be in flight in the
	// daemon: the restarted controller holds the reservation...
	j.held = c2.tracker.Physical()
	if err := reconcileFromDocker(c2, ctx); err != nil {
		j.t.Fatal(err)
	}
	j.early = j.reg.deregs()
	// ...until the hold elapsed with repeated inventories without it.
	c2.tracker.AgeAmbiguous(name, ambiguousCreateHold)
	if err := reconcileFromDocker(c2, ctx); err != nil {
		j.t.Fatal(err)
	}
	j.released = j.reg.deregs()
	return "jit-config-for-" + name, nil
}

// TestCrashAfterJITRequestReleasesIdentityOnRestart verifies the recovery
// the durable provisioning intent enables: a crash between the JIT request
// and container creation leaves a container-less provisioning record. The
// next start holds its capacity (the creation may still complete in the
// daemon) and, once the creation is confirmed absent, releases the identity
// GitHub created for it.
func TestCrashAfterJITRequestReleasesIdentityOnRestart(t *testing.T) {
	dir := t.TempDir()
	c, fake := testController(t)
	store, err := state.Open(dir, testInstance)
	if err != nil {
		t.Fatal(err)
	}
	useStore(c, store)
	jit := &crashJIT{t: t, dir: dir, reg: &fakeRegistry{def: offline}}
	c.SetJITProvider(jit)

	name, _ := provisionOne(t, c, fake)
	if jit.held != 1 || len(jit.early) != 0 {
		t.Fatalf("restarted controller held %d slot(s) and released %v early, want the ambiguous intent held", jit.held, jit.early)
	}
	if len(jit.released) != 1 || jit.released[0] != name {
		t.Fatalf("identities released by the restarted controller = %v, want [%s]", jit.released, name)
	}
}
