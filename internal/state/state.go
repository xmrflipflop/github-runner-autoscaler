// Package state persists the minimal non-secret state required for safe
// reconciliation across controller restarts. Only scale set identities,
// runner names, container IDs, job IDs and lifecycle phases are stored;
// secrets (JIT configs, keys, tokens) are never written to disk.
//
// The state file is versioned. Version 2 groups records by the stable local
// scale set ID and records each scale set's remote identity (normalised
// GitHub scope, scale set name and remote scale set ID). A version 1 file
// (written by single-scale-set 1.x controllers, which had no version field)
// is migrated on load: its records are kept in a separate legacy section
// until a scale set explicitly adopts them (see Store.AdoptLegacy); they are
// never discarded because a configuration file was introduced.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
)

// SchemaVersion is the state file version written by this controller.
const SchemaVersion = 2

// Phase is the lifecycle phase of a tracked runner.
type Phase string

const (
	PhaseProvisioning Phase = "provisioning"
	PhaseIdle         Phase = "idle"
	PhaseRunning      Phase = "running"
	PhaseCleaning     Phase = "cleaning"
	PhaseFailed       Phase = "failed"
	PhaseUnknown      Phase = "unknown"
)

// String returns the phase as a string.
func (p Phase) String() string { return string(p) }

// RunnerRecord describes one tracked runner container. A provisioning record
// is a provisioning intent (written before GitHub or Docker are called), a
// cleaning record a cleanup intent.
type RunnerRecord struct {
	Name        string `json:"name"`
	ContainerID string `json:"container_id"`
	JobID       string `json:"job_id,omitempty"`
	Phase       Phase  `json:"phase"`
	StartedAt   string `json:"started_at,omitempty"` // RFC3339, informational only
}

// Identity is the remote identity a local scale set ID was last bound to.
// Changing it while the scale set owns runners is refused by the controller:
// ownership is never transferred silently.
type Identity struct {
	// GitHubURL is the normalised registration scope (config.Scope.Key).
	GitHubURL string `json:"github_url"`
	// Name is the remote scale set name.
	Name string `json:"scale_set_name"`
	// RemoteID is the remote scale set ID once resolved (0 = not yet).
	RemoteID int `json:"scale_set_id,omitempty"`
}

// ScaleSetState is the persisted state of one scale set.
type ScaleSetState struct {
	Identity
	Runners []RunnerRecord `json:"runners"`
	// PendingDeregistrations lists runner names whose GitHub identity must
	// still be deregistered after their container was confirmed gone. They
	// survive restarts so a pending cleanup resumes on the next start.
	PendingDeregistrations []string `json:"pending_deregistrations,omitempty"`
}

// Empty reports whether the scale set owns no runner record and no pending
// deregistration.
func (s *ScaleSetState) Empty() bool {
	return s == nil || (len(s.Runners) == 0 && len(s.PendingDeregistrations) == 0)
}

// Snapshot is the complete persisted state (version 2).
type Snapshot struct {
	Version    int                       `json:"version"`
	InstanceID string                    `json:"instance_id"`
	ScaleSets  map[string]*ScaleSetState `json:"scale_sets"`
	// Legacy holds the records of a migrated version 1 file until a scale
	// set adopts them.
	Legacy *ScaleSetState `json:"legacy,omitempty"`
}

// snapshotV1 is the version 1 (1.x, single scale set) layout.
type snapshotV1 struct {
	InstanceID             string         `json:"instance_id"`
	Runners                []RunnerRecord `json:"runners"`
	PendingDeregistrations []string       `json:"pending_deregistrations,omitempty"`
}

// Store persists snapshots atomically to a directory. A store with an empty
// directory keeps state in memory only, which is a valid ephemeral
// deployment mode: reconciliation then relies solely on Docker ownership
// labels and GitHub runner state.
type Store struct {
	mu    sync.Mutex
	dir   string
	snap  Snapshot
	dirty bool
	// migrated reports that a version 1 file was loaded.
	migrated bool
}

// ErrUnsupportedVersion reports a state file written by a newer controller.
var ErrUnsupportedVersion = errors.New("unsupported state file version")

// ErrForeignState reports a state file that belongs to a different
// controller instance and still references runners.
var ErrForeignState = errors.New("state file belongs to a different controller instance")

// Open loads state from dir (if present) and returns a store. If dir is
// empty, the store is ephemeral (in-memory only).
//
// A corrupt file degrades to fresh state (Docker ownership labels then drive
// recovery). A file written by a newer controller (version > SchemaVersion)
// is refused rather than overwritten. A file of another controller instance
// that still references runners is refused: adopting it would act on the
// other instance's runners, and overwriting it would lose them.
func Open(dir, instanceID string) (*Store, error) {
	s := &Store{dir: dir, snap: newSnapshot(instanceID)}
	if dir == "" {
		return s, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create state directory: %w", err)
	}
	// #nosec G304 -- dir is operator-provided configuration (STATE_DIR);
	// the filename is fixed.
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, fmt.Errorf("failed to read state file: %w", err)
	}
	var head struct {
		Version    int    `json:"version"`
		InstanceID string `json:"instance_id"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		// Corrupt state must not brick the controller: start fresh but keep
		// the instance ID, and let Docker-label reconciliation recover.
		return s, nil //nolint:nilerr // intentional: corrupt state degrades to fresh state
	}
	if head.Version > SchemaVersion {
		return nil, fmt.Errorf("%w: %s has version %d, this controller supports up to %d; refusing to overwrite state written by a newer controller (upgrade the controller, see docs/upgrades.md)",
			ErrUnsupportedVersion, filepath.Join(dir, "state.json"), head.Version, SchemaVersion)
	}

	var loaded Snapshot
	migrated := false
	if head.Version == 0 {
		var v1 snapshotV1
		if err := json.Unmarshal(data, &v1); err != nil {
			return s, nil //nolint:nilerr // intentional: corrupt state degrades to fresh state
		}
		loaded = newSnapshot(v1.InstanceID)
		if len(v1.Runners) > 0 || len(v1.PendingDeregistrations) > 0 {
			loaded.Legacy = &ScaleSetState{Runners: v1.Runners, PendingDeregistrations: v1.PendingDeregistrations}
		}
		migrated = true
	} else if err := json.Unmarshal(data, &loaded); err != nil {
		return s, nil //nolint:nilerr // intentional: corrupt state degrades to fresh state
	}
	if loaded.ScaleSets == nil {
		loaded.ScaleSets = map[string]*ScaleSetState{}
	}
	if loaded.InstanceID != "" && loaded.InstanceID != instanceID {
		if !loaded.Legacy.Empty() || loaded.ownsAnything() {
			return nil, fmt.Errorf("%w: %s belongs to instance %q but CONTROLLER_INSTANCE_ID is %q and the file still references runners; "+
				"restore the previous CONTROLLER_INSTANCE_ID, or drain that instance before reusing the state directory",
				ErrForeignState, filepath.Join(dir, "state.json"), loaded.InstanceID, instanceID)
		}
		// An empty state file of another instance carries nothing to
		// protect.
		return s, nil
	}
	loaded.Version = SchemaVersion
	loaded.InstanceID = instanceID
	s.snap = loaded
	s.migrated = migrated
	s.dirty = migrated
	return s, nil
}

func newSnapshot(instanceID string) Snapshot {
	return Snapshot{Version: SchemaVersion, InstanceID: instanceID, ScaleSets: map[string]*ScaleSetState{}}
}

func (s *Snapshot) ownsAnything() bool {
	for _, ss := range s.ScaleSets {
		if !ss.Empty() {
			return true
		}
	}
	return false
}

// InstanceID returns the stable instance identifier.
func (s *Store) InstanceID() string { return s.snap.InstanceID }

// Migrated reports whether a version 1 state file was loaded.
func (s *Store) Migrated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.migrated
}

// ScaleSetIDs returns the local scale set IDs that have a state section,
// sorted.
func (s *Store) ScaleSetIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.snap.ScaleSets))
	for id := range s.snap.ScaleSets {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Section returns a copy of the persisted state of one scale set.
func (s *Store) Section(id string) (ScaleSetState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.snap.ScaleSets[id]
	if !ok {
		return ScaleSetState{}, false
	}
	return copySection(ss), true
}

func copySection(ss *ScaleSetState) ScaleSetState {
	return ScaleSetState{
		Identity:               ss.Identity,
		Runners:                append([]RunnerRecord(nil), ss.Runners...),
		PendingDeregistrations: append([]string(nil), ss.PendingDeregistrations...),
	}
}

// SetIdentity records the remote identity of a scale set.
func (s *Store) SetIdentity(id string, ident Identity) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.section(id)
	if ss.Identity != ident {
		ss.Identity = ident
		s.dirty = true
	}
}

// DropSection removes the state section of a scale set. It refuses to drop a
// section that still references runners or pending deregistrations.
func (s *Store) DropSection(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.snap.ScaleSets[id]
	if !ok {
		return nil
	}
	if !ss.Empty() {
		return fmt.Errorf("state section %q still references runners", id)
	}
	delete(s.snap.ScaleSets, id)
	s.dirty = true
	return nil
}

// Legacy returns a copy of the migrated version 1 records not yet adopted
// by a scale set.
func (s *Store) Legacy() (ScaleSetState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snap.Legacy.Empty() {
		return ScaleSetState{}, false
	}
	return copySection(s.snap.Legacy), true
}

// AdoptLegacy moves the migrated version 1 records into the section of the
// scale set id (records already present there win). It is a no-op without
// legacy records.
func (s *Store) AdoptLegacy(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snap.Legacy.Empty() {
		s.snap.Legacy = nil
		return
	}
	ss := s.section(id)
	have := map[string]bool{}
	for _, r := range ss.Runners {
		have[r.Name] = true
	}
	for _, r := range s.snap.Legacy.Runners {
		if !have[r.Name] {
			ss.Runners = append(ss.Runners, r)
		}
	}
	for _, n := range s.snap.Legacy.PendingDeregistrations {
		if !contains(ss.PendingDeregistrations, n) {
			ss.PendingDeregistrations = append(ss.PendingDeregistrations, n)
		}
	}
	s.snap.Legacy = nil
	s.dirty = true
}

// ScaleSet returns the view of one scale set's records. All views share the
// store's lock and file; Flush writes the whole snapshot.
func (s *Store) ScaleSet(id string) *ScaleSetStore { return &ScaleSetStore{store: s, id: id} }

// section returns (creating) the section of id. Callers hold s.mu.
func (s *Store) section(id string) *ScaleSetState {
	ss, ok := s.snap.ScaleSets[id]
	if !ok {
		ss = &ScaleSetState{}
		s.snap.ScaleSets[id] = ss
	}
	return ss
}

// Flush writes the state atomically if it changed. Writes use a temporary
// file plus rename so a crash never leaves a partially written state file;
// the file and the directory entry are synced so a flushed intent survives
// a host crash, not only a process crash.
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dir == "" || !s.dirty {
		return nil
	}
	data, err := json.MarshalIndent(s.snap, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, "state.json.tmp")
	if err := writeSynced(tmp, data); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, filepath.Join(s.dir, "state.json")); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := syncDir(s.dir); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

// ScaleSetStore is the view of one scale set's persisted records.
type ScaleSetStore struct {
	store *Store
	id    string
}

// ID returns the local scale set ID of the view.
func (v *ScaleSetStore) ID() string { return v.id }

// InstanceID returns the stable instance identifier.
func (v *ScaleSetStore) InstanceID() string { return v.store.InstanceID() }

// Flush writes the whole snapshot (see Store.Flush).
func (v *ScaleSetStore) Flush() error { return v.store.Flush() }

// Runners returns a copy of the scale set's tracked runners.
func (v *ScaleSetStore) Runners() []RunnerRecord {
	v.store.mu.Lock()
	defer v.store.mu.Unlock()
	ss, ok := v.store.snap.ScaleSets[v.id]
	if !ok {
		return []RunnerRecord{}
	}
	return append([]RunnerRecord{}, ss.Runners...)
}

// Upsert adds or updates a runner record.
func (v *ScaleSetStore) Upsert(rec RunnerRecord) {
	v.store.mu.Lock()
	defer v.store.mu.Unlock()
	ss := v.store.section(v.id)
	for i, r := range ss.Runners {
		if r.Name == rec.Name {
			if r != rec {
				ss.Runners[i] = rec
				v.store.dirty = true
			}
			return
		}
	}
	ss.Runners = append(ss.Runners, rec)
	v.store.dirty = true
}

// Delete removes a runner record by name.
func (v *ScaleSetStore) Delete(name string) {
	v.store.mu.Lock()
	defer v.store.mu.Unlock()
	ss, ok := v.store.snap.ScaleSets[v.id]
	if !ok {
		return
	}
	kept := ss.Runners[:0]
	for _, r := range ss.Runners {
		if r.Name != name {
			kept = append(kept, r)
		}
	}
	if len(kept) != len(ss.Runners) {
		v.store.dirty = true
	}
	ss.Runners = kept
}

// PendingDeregistrations returns a copy of the runner names whose GitHub
// identity deregistration is still pending.
func (v *ScaleSetStore) PendingDeregistrations() []string {
	v.store.mu.Lock()
	defer v.store.mu.Unlock()
	ss, ok := v.store.snap.ScaleSets[v.id]
	if !ok {
		return nil
	}
	return append([]string(nil), ss.PendingDeregistrations...)
}

// AddPendingDeregistration records a pending identity deregistration. It is
// idempotent.
func (v *ScaleSetStore) AddPendingDeregistration(name string) {
	v.store.mu.Lock()
	defer v.store.mu.Unlock()
	ss := v.store.section(v.id)
	if contains(ss.PendingDeregistrations, name) {
		return
	}
	ss.PendingDeregistrations = append(ss.PendingDeregistrations, name)
	v.store.dirty = true
}

// RemovePendingDeregistration drops a pending identity deregistration once it
// has ended (deregistered, absent, not owned, or given up).
func (v *ScaleSetStore) RemovePendingDeregistration(name string) {
	v.store.mu.Lock()
	defer v.store.mu.Unlock()
	ss, ok := v.store.snap.ScaleSets[v.id]
	if !ok {
		return
	}
	kept := ss.PendingDeregistrations[:0]
	for _, n := range ss.PendingDeregistrations {
		if n != name {
			kept = append(kept, n)
		}
	}
	if len(kept) != len(ss.PendingDeregistrations) {
		v.store.dirty = true
	}
	ss.PendingDeregistrations = kept
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// writeSynced writes data to path and syncs it to stable storage.
func writeSynced(path string, data []byte) error {
	// #nosec G304 -- path is the fixed temporary file inside the
	// operator-provided STATE_DIR.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// syncDir syncs a directory so a rename inside it is durable.
func syncDir(dir string) error {
	// #nosec G304 -- dir is operator-provided configuration (STATE_DIR).
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// lockFileName is the instance lock inside the state directory.
const lockFileName = "controller.lock"

// AcquireInstanceLock takes an exclusive, advisory lock on the state
// directory so two controller processes cannot share one state directory and
// ownership identity (they would race on the same runner containers). The
// lock is held for the lifetime of the returned release function; the lock
// file is released automatically when the process exits. An empty dir is
// ephemeral mode: there is no shared state to protect, so locking is a
// no-op. Contention fails closed (an error) rather than starting a second
// controller.
func AcquireInstanceLock(dir string) (func(), error) {
	noop := func() {}
	if dir == "" {
		return noop, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create state directory: %w", err)
	}
	// #nosec G304 -- dir is operator-provided configuration (STATE_DIR);
	// the lock file name is fixed.
	f, err := os.OpenFile(filepath.Join(dir, lockFileName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("failed to open instance lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another controller instance already holds the state directory lock (%s): refusing to start a second controller sharing this state and ownership identity", lockFileName)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
