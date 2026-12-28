package controller

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/google/uuid"
)

// errScriptDone ends a fake session's script: the session then blocks like
// an idle long poll until the context is canceled.
var errScriptDone = errors.New("script done")

// fakeSession is a scripted listener.Client. The production session
// supervisor runs the real upstream listener over it, so tests exercise the
// listener integration path (initial statistics, polling with the advertised
// capacity, acknowledgement, acquisition).
type fakeSession struct {
	mu         sync.Mutex
	stats      scaleset.RunnerScaleSetStatistic
	next       func(ctx context.Context, lastID, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error)
	capacities []int
	acquired   []int64
	acquireErr error
	deleted    []int
	closed     bool
	done       chan struct{} // closed when the script ended
	doneOnce   sync.Once
}

func newFakeSession(next func(ctx context.Context, lastID, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error)) *fakeSession {
	return &fakeSession{next: next, done: make(chan struct{})}
}

func (f *fakeSession) GetMessage(ctx context.Context, lastID, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error) {
	f.mu.Lock()
	f.capacities = append(f.capacities, maxCapacity)
	next := f.next
	f.mu.Unlock()
	if next != nil {
		msg, err := next(ctx, lastID, maxCapacity)
		if !errors.Is(err, errScriptDone) {
			return msg, err
		}
	}
	f.doneOnce.Do(func() { close(f.done) })
	<-ctx.Done()
	return nil, ctx.Err()
}

func (f *fakeSession) DeleteMessage(_ context.Context, id int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, id)
	return nil
}

func (f *fakeSession) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.acquireErr != nil {
		return nil, f.acquireErr
	}
	f.acquired = append(f.acquired, ids...)
	return ids, nil
}

func (f *fakeSession) Session() scaleset.RunnerScaleSetSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	stats := f.stats
	return scaleset.RunnerScaleSetSession{SessionID: uuid.New(), Statistics: &stats}
}

func (f *fakeSession) Close(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeSession) maxCapacities() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.capacities...)
}

// serveWith runs m.serve with the given sessions per scale set ID until
// every listed session's script ended (or the timeout), then cancels and
// waits for serve to return.
func serveWith(t *testing.T, m *Manager, sessions map[string]*fakeSession, timeout time.Duration) error {
	t.Helper()
	m.openSession = func(_ context.Context, c *Controller) (messageSession, error) {
		if s, ok := sessions[c.ss.ID]; ok {
			return s, nil
		}
		return nil, errors.New("no scripted session")
	}
	m.sessionBackoff = func(int) time.Duration { return time.Millisecond }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- m.serve(ctx) }()
	deadline := time.After(timeout)
	for id, s := range sessions {
		select {
		case <-s.done:
		case <-deadline:
			t.Errorf("session of %s did not finish its script within %s", id, timeout)
		}
	}
	cancel()
	select {
	case err := <-errCh:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("serve did not return after cancellation")
		return nil
	}
}

func (f *fakeSession) acquiredIDs() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.acquired...)
}
