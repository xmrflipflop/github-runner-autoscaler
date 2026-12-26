// Package state persists the minimal non-secret state required for safe
// reconciliation across controller restarts. Only runner names, container
// IDs and lifecycle phases are stored; secrets (JIT configs, keys, tokens)
// are never written to disk.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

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

// RunnerRecord describes one tracked runner container.
type RunnerRecord struct {
	Name        string `json:"name"`
	ContainerID string `json:"container_id"`
	JobID       string `json:"job_id,omitempty"`
	Phase       Phase  `json:"phase"`
	StartedAt   string `json:"started_at,omitempty"` // RFC3339, informational only
}

// Snapshot is the complete persisted state.
type Snapshot struct {
	InstanceID string         `json:"instance_id"`
	Runners    []RunnerRecord `json:"runners"`
	// PendingDeregistrations lists runner names whose GitHub identity must
	// still be deregistered after their container was confirmed gone. They
	// survive restarts so a pending cleanup resumes on the next start.
	// Runner names are not secret.
	PendingDeregistrations []string `json:"pending_deregistrations,omitempty"`
}

// Store persists snapshots atomically to a directory. A zero Store (or one
// with an empty directory) keeps state in memory only, which is a valid
// ephemeral deployment mode: reconciliation then relies solely on Docker
// ownership labels and GitHub runner state.
type Store struct {
	mu    sync.Mutex
	dir   string
	snap  Snapshot
	dirty bool
}

// Open loads state from dir (if present) and returns a store. If dir is
// empty, the store is ephemeral (in-memory only).
func Open(dir, instanceID string) (*Store, error) {
	s := &Store{dir: dir, snap: Snapshot{InstanceID: instanceID}}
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
	var loaded Snapshot
	if err := json.Unmarshal(data, &loaded); err != nil {
		// Corrupt state must not brick the controller: start fresh but keep
		// the instance ID, and let Docker-label reconciliation recover.
		return s, nil //nolint:nilerr // intentional: corrupt state degrades to fresh state
	}
	if loaded.InstanceID != "" && loaded.InstanceID != instanceID {
		// State belongs to a different instance; ignore it rather than
		// corrupting another controller's state.
		return s, nil
	}
	s.snap = loaded
	return s, nil
}

// InstanceID returns the stable instance identifier.
func (s *Store) InstanceID() string { return s.snap.InstanceID }

// Runners returns a copy of the tracked runners.
func (s *Store) Runners() []RunnerRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]RunnerRecord, len(s.snap.Runners))
	copy(out, s.snap.Runners)
	return out
}

// Upsert adds or updates a runner record.
func (s *Store) Upsert(rec RunnerRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, r := range s.snap.Runners {
		if r.Name == rec.Name {
			s.snap.Runners[i] = rec
			s.dirty = true
			return
		}
	}
	s.snap.Runners = append(s.snap.Runners, rec)
	s.dirty = true
}

// Delete removes a runner record by name.
func (s *Store) Delete(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.snap.Runners[:0]
	for _, r := range s.snap.Runners {
		if r.Name != name {
			kept = append(kept, r)
		}
	}
	if len(kept) != len(s.snap.Runners) {
		s.dirty = true
	}
	s.snap.Runners = kept
}

// PendingDeregistrations returns a copy of the runner names whose GitHub
// identity deregistration is still pending.
func (s *Store) PendingDeregistrations() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.snap.PendingDeregistrations...)
}

// AddPendingDeregistration records a pending identity deregistration. It is
// idempotent.
func (s *Store) AddPendingDeregistration(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.snap.PendingDeregistrations {
		if n == name {
			return
		}
	}
	s.snap.PendingDeregistrations = append(s.snap.PendingDeregistrations, name)
	s.dirty = true
}

// RemovePendingDeregistration drops a pending identity deregistration once it
// has ended (deregistered, absent, not owned, or given up).
func (s *Store) RemovePendingDeregistration(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.snap.PendingDeregistrations[:0]
	for _, n := range s.snap.PendingDeregistrations {
		if n != name {
			kept = append(kept, n)
		}
	}
	if len(kept) != len(s.snap.PendingDeregistrations) {
		s.dirty = true
	}
	s.snap.PendingDeregistrations = kept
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
