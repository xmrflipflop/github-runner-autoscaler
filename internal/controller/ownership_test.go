package controller

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/actions/scaleset"
	"github.com/docker/docker/api/types/container"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/docker"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/reconcile"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/state"
)

// P1.3 regression tests: strict ownership validation before recovery and
// removal. These managers use the production classification rules.

// strictManager returns a manager whose fakes classify with
// docker.ClassifyLabels and whose scale sets start UNRESOLVED (as at
// startup).
func strictManager(t *testing.T, cfg *config.Config, sets ...config.ScaleSet) (*Manager, []*fakeProvisioner) {
	t.Helper()
	m, fakes := newTestManager(t, cfg, sets...)
	for i, c := range m.pools {
		fakes[i].strict = &docker.Owner{LocalID: c.ss.ID, GitHubURL: c.ss.Scope.Key(), Name: c.ss.Name, AdoptLegacy: c.ss.AdoptLegacyRunners}
		c.scaleSetID = 0
	}
	m.inventoryOK = false
	return m, fakes
}

// fullLabels is the complete current-format identity of a container.
func fullLabels(c *Controller, runner string, remoteID int) map[string]string {
	l := labelsFor(c.ss.ID, runner)
	l[docker.LabelGitHubURL] = c.ss.Scope.Key()
	l[docker.LabelScaleSet] = strconv.Itoa(remoteID)
	l[docker.LabelScaleSetName] = c.ss.Name
	return l
}

func without(l map[string]string, key string) map[string]string {
	out := map[string]string{}
	for k, v := range l {
		if k != key {
			out[k] = v
		}
	}
	return out
}

// TestStartupRefusesIncompleteOwnership: containers that match a scale
// set's local ID but miss (or contradict) part of the identity are never
// accepted because other labels match; startup refuses with an actionable
// diagnostic and removes nothing (even exited containers).
func TestStartupRefusesIncompleteOwnership(t *testing.T) {
	cases := []struct {
		name   string
		labels func(c *Controller) map[string]string
		state  container.ContainerState
		want   string
	}{
		{"matching local ID, missing scope label", func(c *Controller) map[string]string {
			return without(fullLabels(c, "runner-1", 7), docker.LabelGitHubURL)
		}, stateRunning, "missing " + docker.LabelGitHubURL},
		{"matching scope, missing remote scale set ID", func(c *Controller) map[string]string {
			return without(fullLabels(c, "runner-1", 7), docker.LabelScaleSet)
		}, stateRunning, "missing " + docker.LabelScaleSet},
		{"conflicting remote scale set ID", func(c *Controller) map[string]string {
			return fullLabels(c, "runner-1", 8)
		}, stateRunning, `scale-set-id="8"`},
		{"exited container with incomplete ownership", func(c *Controller) map[string]string {
			return without(fullLabels(c, "runner-1", 7), docker.LabelScaleSetName)
		}, testStateExited, "missing " + docker.LabelScaleSetName},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, fakes := strictManager(t, testConfig(2, 2), testScaleSet("repo-a", 2), testScaleSet("repo-b", 2))
			a := m.pools[0]
			m.store.SetIdentity("repo-a", state.Identity{GitHubURL: a.ss.Scope.Key(), Name: a.ss.Name, RemoteID: 7})
			fakes[0].listResult = []container.Summary{{ID: "cid-1", State: tc.state, Labels: tc.labels(a)}}
			err := m.recover(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "repo-a") {
				t.Fatalf("recover = %v, want a refusal mentioning %q", err, tc.want)
			}
			if len(fakes[0].removed) != 0 {
				t.Fatalf("removed %v before ownership was verified", fakes[0].removed)
			}
		})
	}
}

// TestUnverifiedContainersAreNotRemovedUntilResolved: without a recorded
// remote identity, containers are tracked and counted but unverified; an
// exited one is removed only after the remote scale set was resolved and
// matches. No GitHub call is made during startup recovery.
func TestUnverifiedContainersAreNotRemovedUntilResolved(t *testing.T) {
	m, fakes := strictManager(t, testConfig(2, 2), testScaleSet("repo-a", 2))
	a := m.pools[0]
	reg := &fakeRegistry{def: absent, err: errors.New("GitHub unavailable")}
	a.SetRunnerRegistry(reg)
	fakes[0].live = true
	fakes[0].addContainer(cidDead, "runner-dead", testStateExited)
	fakes[0].addContainer("cid-live", "runner-live", stateRunning)
	if err := m.recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if reg.calls != 0 || reg.deregCalls != 0 {
		t.Fatalf("startup recovery called GitHub (%d lookups, %d deregistrations)", reg.calls, reg.deregCalls)
	}
	if len(fakes[0].removed) != 0 {
		t.Fatalf("removed %v before the remote identity was established", fakes[0].removed)
	}
	if a.tracker.Physical() != 2 {
		t.Fatalf("physical = %d, want both unverified containers counted", a.tracker.Physical())
	}
	if r, _ := a.tracker.Get("runner-dead"); r.Phase != reconcile.PhaseCleaning {
		t.Fatalf("exited unverified container phase = %s, want cleaning (retried once verified)", r.Phase)
	}
	// Ticks before resolution never remove it either.
	m.tick(context.Background())
	if len(fakes[0].removed) != 0 {
		t.Fatal("removed before resolution")
	}
	// Resolution establishes the identity (remote ID 1, matching the
	// labels); the cleanup proceeds.
	if err := a.resolve(context.Background(), &scaleset.RunnerScaleSet{ID: 1, Name: testScaleSetName}); err != nil {
		t.Fatal(err)
	}
	a.cleanupRetry = map[string]retryState{}
	m.tick(context.Background())
	if len(fakes[0].removed) != 1 || fakes[0].removed[0] != cidDead {
		t.Fatalf("removed %v after verification, want the exited container", fakes[0].removed)
	}
	if _, ok := a.tracker.Get("runner-live"); !ok {
		t.Fatal("running container not preserved")
	}
}

// TestPersistedIdentityDifferingFromResolvedFailsClosed: a scale set
// whose recorded remote identity differs from the newly resolved one never
// transfers its runners.
func TestPersistedIdentityDifferingFromResolvedFailsClosed(t *testing.T) {
	m, fakes := strictManager(t, testConfig(2, 2), testScaleSet("repo-a", 2))
	a := m.pools[0]
	m.store.SetIdentity("repo-a", state.Identity{GitHubURL: a.ss.Scope.Key(), Name: a.ss.Name, RemoteID: 7})
	fakes[0].listResult = []container.Summary{{ID: "cid-1", State: stateRunning, Labels: fullLabels(a, "runner-1", 7)}}
	if err := m.recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := a.resolve(context.Background(), &scaleset.RunnerScaleSet{ID: 9, Name: testScaleSetName}); err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatalf("resolve = %v, want a fail-closed refusal", err)
	}
	if a.ScaleSetID() != 0 {
		t.Fatal("replacement identity adopted while runners of the original remain")
	}
}

// TestIdenticalRemoteIDsAndNamesInDifferentRepositories: two scale sets
// with the same remote numeric ID and the same name in different
// repositories attribute only their own containers.
func TestIdenticalRemoteIDsAndNamesInDifferentRepositories(t *testing.T) {
	m, fakes := strictManager(t, testConfig(4, 4), testScaleSet("repo-a", 2), testScaleSet("repo-b", 2))
	a, b := m.pools[0], m.pools[1]
	for _, c := range m.pools {
		m.store.SetIdentity(c.ss.ID, state.Identity{GitHubURL: c.ss.Scope.Key(), Name: c.ss.Name, RemoteID: 7})
	}
	fakes[0].listResult = []container.Summary{{ID: "cid-a", State: stateRunning, Labels: fullLabels(a, "runner-a", 7)}}
	fakes[1].listResult = []container.Summary{{ID: "cid-b", State: stateRunning, Labels: fullLabels(b, "runner-b", 7)}}
	if err := m.recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.tracker.Get("runner-b"); ok {
		t.Fatal("repo-a adopted repo-b's container")
	}
	if _, ok := b.tracker.Get("runner-a"); ok {
		t.Fatal("repo-b adopted repo-a's container")
	}
	if a.tracker.Physical() != 1 || b.tracker.Physical() != 1 {
		t.Fatalf("physical a=%d b=%d", a.tracker.Physical(), b.tracker.Physical())
	}
}

// TestLegacyAdoptionRequiresMatchingIdentity: a legitimate 1.x container is
// adopted by the adopter (unverified until its remote ID is known); an
// adopter configured for another scale set name refuses it.
func TestLegacyAdoptionRequiresMatchingIdentity(t *testing.T) {
	legacy := func() map[string]string {
		l := managedLabels("runner-old")
		l[docker.LabelScaleSet] = "5"
		l[docker.LabelScaleSetName] = testScaleSetName
		return l
	}
	t.Run("legitimate", func(t *testing.T) {
		m, fakes := strictManager(t, testConfig(2, 2), testScaleSet(config.LegacyScaleSetID, 2))
		fakes[0].listResult = []container.Summary{{ID: cidOld, State: stateRunning, Labels: legacy()}}
		if err := m.recover(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, ok := m.pools[0].tracker.Get("runner-old"); !ok {
			t.Fatal("legacy container not adopted")
		}
		if err := m.pools[0].resolve(context.Background(), &scaleset.RunnerScaleSet{ID: 5, Name: testScaleSetName}); err != nil {
			t.Fatalf("resolve to the 1.x scale set: %v", err)
		}
	})
	t.Run("incorrect adoption configuration", func(t *testing.T) {
		ss := testScaleSet(config.LegacyScaleSetID, 2)
		ss.Name = "another-scale-set"
		m, fakes := strictManager(t, testConfig(2, 2), ss)
		fakes[0].listResult = []container.Summary{{ID: cidOld, State: stateRunning, Labels: legacy()}}
		err := m.recover(context.Background())
		if err == nil || !strings.Contains(err.Error(), "legacy (1.x) scale set") {
			t.Fatalf("recover = %v, want a refusal", err)
		}
	})
	t.Run("malformed current-format container is not legacy", func(t *testing.T) {
		m, fakes := strictManager(t, testConfig(2, 2), testScaleSet(config.LegacyScaleSetID, 2))
		l := legacy()
		l[docker.LabelGitHubURL] = m.pools[0].ss.Scope.Key() // scope label but no local ID
		fakes[0].listResult = []container.Summary{{ID: "cid-bad", State: stateRunning, Labels: l}}
		if err := m.recover(context.Background()); err == nil {
			t.Fatal("malformed container adopted as legacy")
		}
	})
}

// TestRuntimeQuarantineRetainsCapacity: a container with incomplete
// ownership appearing at runtime is quarantined: counted against global
// capacity, never removed (even exited), never adopted, and it blocks
// provisioning of the scale set it claims while others continue.
func TestRuntimeQuarantineRetainsCapacity(t *testing.T) {
	m, fakes := newTestManager(t, testConfig(3, 3), testScaleSet("repo-a", 3), testScaleSet("repo-b", 3))
	for i, c := range m.pools {
		fakes[i].strict = &docker.Owner{LocalID: c.ss.ID, GitHubURL: c.ss.Scope.Key(), Name: c.ss.Name}
		fakes[i].resolvedID = 1
	}
	a, b := m.pools[0], m.pools[1]
	bad := without(fullLabels(a, "runner-bad", 1), docker.LabelGitHubURL)
	m.daemon.(*fakeDaemon).extra = []container.Summary{{ID: "cid-bad", State: testStateExited, Labels: bad}}
	demand(a, 2)
	demand(b, 3)
	m.tick(context.Background())
	if m.quarantined != 1 || a.quarantined != 1 {
		t.Fatalf("quarantined global=%d repo-a=%d", m.quarantined, a.quarantined)
	}
	if fakes[0].createdCount() != 0 {
		t.Fatal("repo-a provisioned while a container claiming it is quarantined")
	}
	if got := fakes[1].createdCount(); got != 2 {
		t.Fatalf("repo-b created %d, want 2 (global 3 minus the quarantined container)", got)
	}
	if len(fakes[0].removed)+len(fakes[1].removed) != 0 {
		t.Fatal("quarantined container removed")
	}
	if _, ok := a.tracker.Get("runner-bad"); ok {
		t.Fatal("quarantined container adopted")
	}
	if m.ReadinessDetails()[ReadyScheduler] {
		t.Fatal("scheduler readiness must report the quarantine")
	}
}

// TestCrossScaleSetDeregistrationRejected: identities of another scale set
// are never deregistered (GitHub-side ownership check) and the pending
// attempt ends.
func TestCrossScaleSetDeregistrationRejected(t *testing.T) {
	m, _ := newTestManager(t, testConfig(2, 2), testScaleSet("repo-a", 2))
	a := m.pools[0]
	reg := &fakeRegistry{def: absent, notOwned: true}
	a.SetRunnerRegistry(reg)
	a.releaseIdentity(context.Background(), "runner-of-repo-b")
	if len(reg.deregs()) != 0 {
		t.Fatalf("deregistered %v", reg.deregs())
	}
	if _, pending := a.pendingDeregister["runner-of-repo-b"]; pending {
		t.Fatal("not-owned identity kept pending")
	}
}
