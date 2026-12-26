package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/actions/scaleset"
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
