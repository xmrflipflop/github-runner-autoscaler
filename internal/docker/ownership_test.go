package docker

import (
	"context"
	"sort"
	"strings"
	"testing"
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
	a := p.ForScaleSet(Owner{LocalID: localA, GitHubURL: urlA})
	b := p.ForScaleSet(Owner{LocalID: localB, GitHubURL: urlB})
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
	adopter := p.ForScaleSet(Owner{LocalID: "default", GitHubURL: urlA, AdoptLegacy: true})
	if got := ids(t, adopter); strings.Join(got, ",") != cLegacy {
		t.Fatalf("legacy adopter lists %v, want the legacy container only", got)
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
	s := p.ForScaleSet(Owner{LocalID: localA, GitHubURL: urlA})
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
