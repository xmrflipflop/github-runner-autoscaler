package docker

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
)

const (
	urlA           = "https://github.com/o/a"
	urlB           = "https://github.com/o/b"
	cA             = "c-a"
	cB             = "c-b"
	cLegacy        = "c-legacy"
	testInstanceID = "test-instance"
	localA         = "repo-a"
	localB         = "repo-b"
	labelTrue      = "true"
)

// ownershipFixture returns a provisioner backed by a fake daemon holding
// containers of two scale sets with IDENTICAL scale set names and remote
// numeric IDs in different repositories, a legacy 1.x container, a
// container of another instance and an unmanaged container.
func ownershipFixture(t *testing.T) (*Provisioner, *fakeAPI) {
	t.Helper()
	api := &fakeAPI{imagePresent: true, existing: map[string]map[string]string{
		cA: {LabelManaged: labelTrue, LabelInstance: testInstanceID, LabelLocalID: localA,
			LabelGitHubURL: urlA, LabelScaleSet: "7", LabelScaleSetName: "ci", LabelRunner: "runner-a"},
		cB: {LabelManaged: labelTrue, LabelInstance: testInstanceID, LabelLocalID: localB,
			LabelGitHubURL: urlB, LabelScaleSet: "7", LabelScaleSetName: "ci", LabelRunner: "runner-b"},
		cLegacy: {LabelManaged: labelTrue, LabelInstance: testInstanceID, LabelScaleSet: "7",
			LabelScaleSetName: "ci", LabelRunner: "runner-legacy"},
		"c-other-instance": {LabelManaged: labelTrue, LabelInstance: "other", LabelLocalID: localA,
			LabelGitHubURL: urlA, LabelRunner: "runner-x"},
		"c-unmanaged": {LabelRunner: "runner-u"},
		// Same local ID, but bound to a different scope: an identity change
		// must never transfer ownership.
		"c-a-moved": {LabelManaged: labelTrue, LabelInstance: testInstanceID, LabelLocalID: localA,
			LabelGitHubURL: "https://github.com/o/elsewhere", LabelRunner: "runner-moved"},
	}}
	p := newTestProvisioner(testConfig(t))
	p.client = api
	return p, api
}

func ids(t *testing.T, s *ScaleSetProvisioner) []string {
	t.Helper()
	list, err := s.ListManaged(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range list {
		out = append(out, c.ID)
	}
	sort.Strings(out)
	return out
}

func TestScaleSetOwnershipIsolation(t *testing.T) {
	p, api := ownershipFixture(t)
	a := p.ForScaleSet(Owner{LocalID: localA, GitHubURL: urlA, Name: "ci"})
	b := p.ForScaleSet(Owner{LocalID: localB, GitHubURL: urlB, Name: "ci"})
	a.SetScaleSetIdentity(7, "ci")
	b.SetScaleSetIdentity(7, "ci") // numeric ID collision across scopes

	if got := ids(t, a); strings.Join(got, ",") != cA {
		t.Fatalf("repo-a lists %v, want only its own container", got)
	}
	if got := ids(t, b); strings.Join(got, ",") != cB {
		t.Fatalf("repo-b lists %v, want only its own container", got)
	}
	// Cross-scale-set removal is refused, as are foreign, unmanaged and
	// identity-changed containers.
	for _, id := range []string{cB, cLegacy, "c-other-instance", "c-unmanaged", "c-a-moved"} {
		if err := a.Remove(context.Background(), id); err == nil {
			t.Errorf("repo-a removed %s", id)
		}
	}
	if len(api.removed) != 0 {
		t.Fatalf("containers removed: %v", api.removed)
	}
	if err := a.Remove(context.Background(), cA); err != nil {
		t.Fatalf("repo-a cannot remove its own container: %v", err)
	}
	if strings.Join(api.removed, ",") != cA {
		t.Fatalf("removed = %v", api.removed)
	}
	// An absent container counts as removed.
	if err := a.Remove(context.Background(), "c-gone"); err != nil {
		t.Fatalf("absent container: %v", err)
	}
}

func TestLegacyContainersOwnedOnlyByAdopter(t *testing.T) {
	p, _ := ownershipFixture(t)
	adopter := p.ForScaleSet(Owner{LocalID: "default", GitHubURL: urlA, Name: "ci", AdoptLegacy: true})
	if got := ids(t, adopter); strings.Join(got, ",") != cLegacy {
		t.Fatalf("legacy adopter lists %v, want the legacy container only", got)
	}
	// Before the remote identity is known the legacy container is tracked
	// but unverified: it is never removed.
	if err := adopter.Remove(context.Background(), cLegacy); !errors.Is(err, ErrOwnershipUnverified) {
		t.Fatalf("remove before verification: %v, want ErrOwnershipUnverified", err)
	}
	adopter.SetExpectedScaleSetID(7) // persisted identity of the 1.x scale set
	if got := adopter.Classify(map[string]string{LabelManaged: labelTrue, LabelInstance: testInstanceID, LabelScaleSet: "7",
		LabelScaleSetName: "CI", LabelRunner: "r"}); got != Owned {
		t.Fatalf("legacy container matching the persisted identity: %s, want owned", got)
	}
	// Once the remote scale set is resolved, a legacy container of a
	// different remote scale set is not adopted.
	adopter.SetScaleSetIdentity(8, "ci")
	if got := ids(t, adopter); len(got) != 0 {
		t.Fatalf("legacy container of scale set 7 adopted by scale set 8: %v", got)
	}
	nonAdopter := p.ForScaleSet(Owner{LocalID: "repo-c", GitHubURL: "https://github.com/o/c"})
	if got := ids(t, nonAdopter); len(got) != 0 {
		t.Fatalf("non-adopting scale set lists %v", got)
	}
}

func TestCreateRunnerCarriesFullOwnershipIdentity(t *testing.T) {
	api := &fakeAPI{imagePresent: true}
	p := newTestProvisioner(testConfig(t))
	p.client = api
	s := p.ForScaleSet(Owner{LocalID: localA, GitHubURL: urlA, Name: "docker-ci"})
	s.SetScaleSetIdentity(42, "docker-ci")
	if _, err := s.CreateRunner(context.Background(), "runner-1", "jit", ""); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		LabelManaged: labelTrue, LabelInstance: testInstanceID, LabelLocalID: localA,
		LabelGitHubURL: urlA, LabelScaleSet: "42", LabelScaleSetName: "docker-ci", LabelRunner: "runner-1",
	}
	for k, v := range want {
		if got := api.createdCfg.Labels[k]; got != v {
			t.Errorf("label %s = %q, want %q", k, got, v)
		}
	}
	if !s.Owns(api.createdCfg.Labels) {
		t.Fatal("a scale set must own the containers it creates")
	}
	other := p.ForScaleSet(Owner{LocalID: localB, GitHubURL: urlB})
	if other.Owns(api.createdCfg.Labels) {
		t.Fatal("another scale set must not own the container")
	}
	if !IsLegacy(map[string]string{LabelManaged: labelTrue}) || IsLegacy(api.createdCfg.Labels) {
		t.Fatal("IsLegacy misclassifies containers")
	}
}

// fullLabels returns the complete current-format identity of a container
// of repo-a (remote scale set 7 named "ci").
func fullLabels() map[string]string {
	return map[string]string{LabelManaged: labelTrue, LabelInstance: testInstanceID, LabelLocalID: localA,
		LabelGitHubURL: urlA, LabelScaleSet: "7", LabelScaleSetName: "ci", LabelRunner: "runner-a"}
}

// TestClassifyRequiresCompleteIdentity verifies that missing labels are
// never accepted because other labels match.
func TestClassifyRequiresCompleteIdentity(t *testing.T) {
	owner := Owner{LocalID: localA, GitHubURL: urlA, Name: "ci"}
	without := func(k string) map[string]string { l := fullLabels(); delete(l, k); return l }
	with := func(k, v string) map[string]string { l := fullLabels(); l[k] = v; return l }
	cases := []struct {
		name    string
		labels  map[string]string
		known   int
		adopter bool
		want    Ownership
	}{
		{"complete", fullLabels(), 7, false, Owned},
		{"complete, remote identity unknown", fullLabels(), 0, false, Unverified},
		{"matching local ID, missing scope label", without(LabelGitHubURL), 7, false, Conflict},
		{"matching scope, missing remote scale set ID", without(LabelScaleSet), 7, false, Conflict},
		{"missing remote scale set ID before resolution", without(LabelScaleSet), 0, false, Conflict},
		{"conflicting remote scale set ID", with(LabelScaleSet, "8"), 7, false, Conflict},
		{"non-numeric remote scale set ID", with(LabelScaleSet, "x"), 7, false, Conflict},
		{"missing scale set name", without(LabelScaleSetName), 7, false, Conflict},
		{"other scale set name", with(LabelScaleSetName, "other"), 7, false, Conflict},
		{"name differs only in case", with(LabelScaleSetName, "CI"), 7, false, Owned},
		{"missing runner name", without(LabelRunner), 7, false, Conflict},
		{"scope re-bound", with(LabelGitHubURL, urlB), 7, false, Conflict},
		{"other local ID", with(LabelLocalID, localB), 7, false, NotOwned},
		{"other instance", with(LabelInstance, "other"), 7, false, NotOwned},
		{"unmanaged", without(LabelManaged), 7, false, NotOwned},
		// A current-format container without its local ID is malformed,
		// never silently treated as legacy (even by the adopter).
		{"current format without local ID, non-adopter", without(LabelLocalID), 7, false, NotOwned},
		{"current format without local ID, adopter", without(LabelLocalID), 7, true, Conflict},
	}
	for _, tc := range cases {
		o := owner
		o.AdoptLegacy = tc.adopter
		if got := ClassifyLabels(tc.labels, testInstanceID, o, tc.known); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// TestLegacyAdoptionValidation covers legitimate and incorrect legacy
// adoption: the adopter must match the 1.x scale set's name and remote ID.
func TestLegacyAdoptionValidation(t *testing.T) {
	legacy := map[string]string{LabelManaged: labelTrue, LabelInstance: testInstanceID,
		LabelScaleSet: "7", LabelScaleSetName: "ci", LabelRunner: "runner-legacy"}
	adopter := Owner{LocalID: "default", GitHubURL: urlA, Name: "ci", AdoptLegacy: true}
	if got := ClassifyLabels(legacy, testInstanceID, adopter, 7); got != Owned {
		t.Fatalf("legitimate legacy adoption: %s", got)
	}
	if got := ClassifyLabels(legacy, testInstanceID, adopter, 0); got != Unverified {
		t.Fatalf("legacy adoption before the remote identity is known: %s", got)
	}
	wrongName := adopter
	wrongName.Name = "other-scale-set"
	if got := ClassifyLabels(legacy, testInstanceID, wrongName, 7); got != Conflict {
		t.Fatalf("adopter configured for another scale set name: %s, want conflict", got)
	}
	if got := ClassifyLabels(legacy, testInstanceID, adopter, 9); got != Conflict {
		t.Fatalf("adopter resolved to another remote scale set: %s, want conflict", got)
	}
	noAdopter := adopter
	noAdopter.AdoptLegacy = false
	if got := ClassifyLabels(legacy, testInstanceID, noAdopter, 7); got != NotOwned {
		t.Fatalf("non-adopter: %s", got)
	}
}

// TestRemoveRequiresVerifiedOwnership verifies destructive operations only
// act on verified containers: unverified and conflicting ones are refused.
func TestRemoveRequiresVerifiedOwnership(t *testing.T) {
	missingScope := fullLabels()
	delete(missingScope, LabelGitHubURL)
	api := &fakeAPI{imagePresent: true, existing: map[string]map[string]string{
		"c-full": fullLabels(), "c-missing-scope": missingScope,
	}}
	p := newTestProvisioner(testConfig(t))
	p.client = api
	a := p.ForScaleSet(Owner{LocalID: localA, GitHubURL: urlA, Name: "ci"})
	if err := a.Remove(context.Background(), "c-full"); !errors.Is(err, ErrOwnershipUnverified) {
		t.Fatalf("remove before the remote identity is known: %v", err)
	}
	a.SetScaleSetIdentity(7, "ci")
	if err := a.Remove(context.Background(), "c-missing-scope"); err == nil {
		t.Fatal("removed a container without a scope label")
	}
	if err := a.Remove(context.Background(), "c-full"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(api.removed, ",") != "c-full" {
		t.Fatalf("removed = %v", api.removed)
	}
}

// TestCreateRunnerRequiresResolvedIdentity verifies no container is created
// without the remote identity it must carry.
func TestCreateRunnerRequiresResolvedIdentity(t *testing.T) {
	api := &fakeAPI{imagePresent: true}
	p := newTestProvisioner(testConfig(t))
	p.client = api
	s := p.ForScaleSet(Owner{LocalID: localA, GitHubURL: urlA, Name: "ci"})
	if _, err := s.CreateRunner(context.Background(), "runner-1", "jit", ""); !errors.Is(err, ErrCreateRejected) {
		t.Fatalf("create without identity: %v", err)
	}
	if len(api.calls) != 0 {
		t.Fatalf("daemon called: %v", api.calls)
	}
}

// TestCreateRunnerClassifiesDefiniteRejections verifies only definitive
// daemon rejections are reported as "nothing created"; timeouts and
// connection failures stay ambiguous.
func TestCreateRunnerClassifiesDefiniteRejections(t *testing.T) {
	for _, tc := range []struct {
		err      error
		definite bool
	}{
		{fmt.Errorf("bad request: %w", cerrdefs.ErrInvalidArgument), true},
		{fmt.Errorf("no such image: %w", cerrdefs.ErrNotFound), true},
		{context.DeadlineExceeded, false},
		{errors.New("connection reset by peer"), false},
		{fmt.Errorf("server error: %w", cerrdefs.ErrInternal), false},
	} {
		api := &fakeAPI{imagePresent: true, createErr: tc.err}
		p := newTestProvisioner(testConfig(t))
		p.client = api
		s := p.ForScaleSet(Owner{LocalID: localA, GitHubURL: urlA, Name: "ci"})
		s.SetScaleSetIdentity(7, "ci")
		_, err := s.CreateRunner(context.Background(), "runner-1", "jit", "")
		if err == nil || errors.Is(err, ErrCreateRejected) != tc.definite {
			t.Errorf("%v: definite=%v, want %v", tc.err, errors.Is(err, ErrCreateRejected), tc.definite)
		}
	}
}
