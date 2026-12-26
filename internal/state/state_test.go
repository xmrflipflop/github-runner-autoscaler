package state

import (
	"os"
	"path/filepath"
	"testing"
)

const testRunner = "runner-1"

func TestStoreAtomicRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir, "instance-1")
	if err != nil {
		t.Fatal(err)
	}
	store.Upsert(RunnerRecord{Name: testRunner, ContainerID: "abc", Phase: PhaseIdle})
	store.Upsert(RunnerRecord{Name: "runner-2", ContainerID: "def", Phase: PhaseRunning})
	if err := store.Flush(); err != nil {
		t.Fatal(err)
	}

	// No temp files left behind.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != "state.json" {
			t.Fatalf("unexpected file in state dir: %s", e.Name())
		}
	}

	reloaded, err := Open(dir, "instance-1")
	if err != nil {
		t.Fatal(err)
	}
	runners := reloaded.Runners()
	if len(runners) != 2 {
		t.Fatalf("expected 2 runners, got %d", len(runners))
	}
	if runners[0].Name != "runner-1" || runners[1].Phase != PhaseRunning {
		t.Fatalf("unexpected records: %+v", runners)
	}
}

func TestStoreDelete(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir, "i")
	if err != nil {
		t.Fatal(err)
	}
	store.Upsert(RunnerRecord{Name: "a", Phase: PhaseIdle})
	store.Upsert(RunnerRecord{Name: "b", Phase: PhaseIdle})
	store.Delete("a")
	if len(store.Runners()) != 1 || store.Runners()[0].Name != "b" {
		t.Fatalf("delete failed: %+v", store.Runners())
	}
}

// TestPendingDeregistrationsPersist verifies that pending identity
// deregistrations survive a restart and are idempotent.
func TestPendingDeregistrationsPersist(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir, "i")
	if err != nil {
		t.Fatal(err)
	}
	store.AddPendingDeregistration("a")
	store.AddPendingDeregistration("a")
	store.AddPendingDeregistration("b")
	if err := store.Flush(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Open(dir, "i")
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.PendingDeregistrations(); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("pending = %v, want [a b]", got)
	}
	reloaded.RemovePendingDeregistration("a")
	if err := reloaded.Flush(); err != nil {
		t.Fatal(err)
	}
	again, _ := Open(dir, "i")
	if got := again.PendingDeregistrations(); len(got) != 1 || got[0] != "b" {
		t.Fatalf("pending after removal = %v, want [b]", got)
	}
}

func TestStoreWrongInstanceIgnored(t *testing.T) {
	dir := t.TempDir()
	store, _ := Open(dir, "instance-1")
	store.Upsert(RunnerRecord{Name: testRunner, Phase: PhaseIdle})
	_ = store.Flush()

	other, err := Open(dir, "instance-2")
	if err != nil {
		t.Fatal(err)
	}
	if len(other.Runners()) != 0 {
		t.Fatal("state from another instance must be ignored")
	}
}

func TestStoreCorruptStateStartsFresh(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := Open(dir, "instance-1")
	if err != nil {
		t.Fatalf("corrupt state must not brick the controller: %v", err)
	}
	if len(store.Runners()) != 0 {
		t.Fatal("expected fresh state")
	}
}

func TestEphemeralStore(t *testing.T) {
	store, err := Open("", "instance-1")
	if err != nil {
		t.Fatal(err)
	}
	store.Upsert(RunnerRecord{Name: "a", Phase: PhaseIdle})
	if err := store.Flush(); err != nil {
		t.Fatal(err)
	}
	if len(store.Runners()) != 1 {
		t.Fatal("in-memory store should retain records")
	}
}

func TestFlushOnlyWhenDirty(t *testing.T) {
	dir := t.TempDir()
	store, _ := Open(dir, "i")
	if err := store.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); err == nil {
		t.Fatal("flush without changes should not write")
	}
}

func TestAcquireInstanceLockIsExclusive(t *testing.T) {
	dir := t.TempDir()
	release, err := AcquireInstanceLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	// A second controller sharing the state directory must fail closed.
	if _, err := AcquireInstanceLock(dir); err == nil {
		release()
		t.Fatal("a second instance must be refused while the lock is held")
	}
	release()
	// After release the lock is available again.
	release2, err := AcquireInstanceLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	release2()
}

func TestAcquireInstanceLockEphemeralIsNoop(t *testing.T) {
	release, err := AcquireInstanceLock("")
	if err != nil {
		t.Fatal(err)
	}
	release()
	release2, err := AcquireInstanceLock("")
	if err != nil {
		t.Fatal(err)
	}
	release2()
}

// TestFlushFailureKeepsChangesPending verifies that a failed write reports
// the error, leaves no temporary file behind and keeps the change pending
// so the next flush writes it.
func TestFlushFailureKeepsChangesPending(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	store, err := Open(dir, "instance-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	store.Upsert(RunnerRecord{Name: testRunner, Phase: PhaseProvisioning})
	if err := store.Flush(); err == nil {
		t.Fatal("expected flush to fail without a state directory")
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json.tmp")); !os.IsNotExist(err) {
		t.Fatalf("temporary file left behind: %v", err)
	}
	reloaded, err := Open(dir, "instance-1")
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Runners(); len(got) != 1 || got[0].Name != testRunner {
		t.Fatalf("runners after retry = %v, want [%s]", got, testRunner)
	}
}
