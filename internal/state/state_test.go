package state

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testRunner   = "runner-1"
	testScaleSet = "repo-a"
)

func TestStoreAtomicRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir, "instance-1")
	if err != nil {
		t.Fatal(err)
	}
	store.ScaleSet(testScaleSet).Upsert(RunnerRecord{Name: testRunner, ContainerID: "abc", Phase: PhaseIdle})
	store.ScaleSet(testScaleSet).Upsert(RunnerRecord{Name: "runner-2", ContainerID: "def", Phase: PhaseRunning})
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
	runners := reloaded.ScaleSet(testScaleSet).Runners()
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
	store.ScaleSet(testScaleSet).Upsert(RunnerRecord{Name: "a", Phase: PhaseIdle})
	store.ScaleSet(testScaleSet).Upsert(RunnerRecord{Name: "b", Phase: PhaseIdle})
	store.ScaleSet(testScaleSet).Delete("a")
	if len(store.ScaleSet(testScaleSet).Runners()) != 1 || store.ScaleSet(testScaleSet).Runners()[0].Name != "b" {
		t.Fatalf("delete failed: %+v", store.ScaleSet(testScaleSet).Runners())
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
	store.ScaleSet(testScaleSet).AddPendingDeregistration("a")
	store.ScaleSet(testScaleSet).AddPendingDeregistration("a")
	store.ScaleSet(testScaleSet).AddPendingDeregistration("b")
	if err := store.Flush(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Open(dir, "i")
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.ScaleSet(testScaleSet).PendingDeregistrations(); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("pending = %v, want [a b]", got)
	}
	reloaded.ScaleSet(testScaleSet).RemovePendingDeregistration("a")
	if err := reloaded.Flush(); err != nil {
		t.Fatal(err)
	}
	again, _ := Open(dir, "i")
	if got := again.ScaleSet(testScaleSet).PendingDeregistrations(); len(got) != 1 || got[0] != "b" {
		t.Fatalf("pending after removal = %v, want [b]", got)
	}
}

func TestStoreWrongInstance(t *testing.T) {
	dir := t.TempDir()
	store, _ := Open(dir, "instance-1")
	store.ScaleSet(testScaleSet).Upsert(RunnerRecord{Name: testRunner, Phase: PhaseIdle})
	_ = store.Flush()

	// State of another instance that still references runners is refused:
	// adopting it would act on that instance's runners, overwriting it would
	// lose them.
	if _, err := Open(dir, "instance-2"); !errors.Is(err, ErrForeignState) {
		t.Fatalf("Open with another instance = %v, want ErrForeignState", err)
	}

	// An empty state file of another instance carries nothing to protect.
	store.ScaleSet(testScaleSet).Delete(testRunner)
	_ = store.Flush()
	other, err := Open(dir, "instance-2")
	if err != nil {
		t.Fatal(err)
	}
	if len(other.ScaleSetIDs()) != 0 {
		t.Fatal("empty state from another instance must be ignored")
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
	if len(store.ScaleSet(testScaleSet).Runners()) != 0 {
		t.Fatal("expected fresh state")
	}
}

func TestEphemeralStore(t *testing.T) {
	store, err := Open("", "instance-1")
	if err != nil {
		t.Fatal(err)
	}
	store.ScaleSet(testScaleSet).Upsert(RunnerRecord{Name: "a", Phase: PhaseIdle})
	if err := store.Flush(); err != nil {
		t.Fatal(err)
	}
	if len(store.ScaleSet(testScaleSet).Runners()) != 1 {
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
	store.ScaleSet(testScaleSet).Upsert(RunnerRecord{Name: testRunner, Phase: PhaseProvisioning})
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
	if got := reloaded.ScaleSet(testScaleSet).Runners(); len(got) != 1 || got[0].Name != testRunner {
		t.Fatalf("runners after retry = %v, want [%s]", got, testRunner)
	}
}

// writeRaw writes a raw state file.
func writeRaw(t *testing.T, dir, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestMigrateVersion1 verifies that a 1.x state file is never discarded:
// its records survive in the legacy section across reloads until a scale
// set adopts them, and adoption preserves every record and pending
// deregistration.
func TestMigrateVersion1(t *testing.T) {
	dir := t.TempDir()
	writeRaw(t, dir, `{"instance_id":"i","runners":[
		{"name":"runner-run","container_id":"c1","job_id":"j1","phase":"running"},
		{"name":"runner-clean","container_id":"c2","phase":"cleaning"}],
		"pending_deregistrations":["runner-gone"]}`)
	store, err := Open(dir, "i")
	if err != nil {
		t.Fatal(err)
	}
	if !store.Migrated() {
		t.Fatal("version 1 file not reported as migrated")
	}
	legacy, ok := store.Legacy()
	if !ok || len(legacy.Runners) != 2 || len(legacy.PendingDeregistrations) != 1 {
		t.Fatalf("legacy section = %+v", legacy)
	}
	// Flushing before adoption keeps the legacy records (written as v2).
	if err := store.Flush(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Open(dir, "i")
	if err != nil {
		t.Fatal(err)
	}
	if l, ok := reloaded.Legacy(); !ok || len(l.Runners) != 2 {
		t.Fatalf("legacy records lost across a flush: %+v", l)
	}
	reloaded.AdoptLegacy("default")
	if _, ok := reloaded.Legacy(); ok {
		t.Fatal("legacy section not cleared after adoption")
	}
	view := reloaded.ScaleSet("default")
	if got := view.Runners(); len(got) != 2 || got[0].JobID != "j1" || got[1].Phase != PhaseCleaning {
		t.Fatalf("adopted runners = %+v", got)
	}
	if got := view.PendingDeregistrations(); len(got) != 1 || got[0] != "runner-gone" {
		t.Fatalf("adopted pending deregistrations = %v", got)
	}
	if err := reloaded.Flush(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "state.json")) // #nosec G304 -- the test's own temporary state file
	if err != nil {
		t.Fatal(err)
	}
	var head struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &head); err != nil || head.Version != SchemaVersion {
		t.Fatalf("written version = %d (%v), want %d", head.Version, err, SchemaVersion)
	}
}

func TestNewerVersionRefused(t *testing.T) {
	dir := t.TempDir()
	writeRaw(t, dir, `{"version":3,"instance_id":"i","scale_sets":{}}`)
	if _, err := Open(dir, "i"); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("Open = %v, want ErrUnsupportedVersion", err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "state.json")) // #nosec G304 -- the test's own temporary state file
	if !strings.Contains(string(data), `"version":3`) {
		t.Fatal("newer state file must not be modified")
	}
}

func TestScaleSetSectionsAreIsolated(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir, "i")
	if err != nil {
		t.Fatal(err)
	}
	a, b := store.ScaleSet("repo-a"), store.ScaleSet("repo-b")
	// Identical runner names in two sections do not collide.
	a.Upsert(RunnerRecord{Name: testRunner, ContainerID: "ca", Phase: PhaseRunning})
	b.Upsert(RunnerRecord{Name: testRunner, ContainerID: "cb", Phase: PhaseIdle})
	b.AddPendingDeregistration("runner-x")
	store.SetIdentity("repo-a", Identity{GitHubURL: "https://github.com/o/a", Name: "ci", RemoteID: 7})
	store.SetIdentity("repo-b", Identity{GitHubURL: "https://github.com/o/b", Name: "ci", RemoteID: 7})
	a.Delete(testRunner)
	if err := store.Flush(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Open(dir, "i")
	if err != nil {
		t.Fatal(err)
	}
	if ids := reloaded.ScaleSetIDs(); len(ids) != 2 || ids[0] != "repo-a" || ids[1] != "repo-b" {
		t.Fatalf("sections = %v", ids)
	}
	if got := reloaded.ScaleSet("repo-a").Runners(); len(got) != 0 {
		t.Fatalf("repo-a runners = %v, delete leaked across sections", got)
	}
	if got := reloaded.ScaleSet("repo-b").Runners(); len(got) != 1 || got[0].ContainerID != "cb" {
		t.Fatalf("repo-b runners = %v", got)
	}
	secA, _ := reloaded.Section("repo-a")
	secB, _ := reloaded.Section("repo-b")
	if secA.RemoteID != 7 || secB.RemoteID != 7 || secA.GitHubURL == secB.GitHubURL {
		t.Fatalf("identities = %+v / %+v", secA.Identity, secB.Identity)
	}
	if err := reloaded.DropSection("repo-b"); err == nil {
		t.Fatal("dropping a section that references runners must fail")
	}
	if err := reloaded.DropSection("repo-a"); err != nil {
		t.Fatal(err)
	}
	if ids := reloaded.ScaleSetIDs(); len(ids) != 1 {
		t.Fatalf("sections after drop = %v", ids)
	}
}
