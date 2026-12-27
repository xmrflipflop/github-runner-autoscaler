package github

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/actions/scaleset"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
)

const (
	ssName    = "docker-ci"
	appClient = "Iv1.a"
)

func scaleSetFor(t *testing.T, id, rawURL, profile string) config.ScaleSet {
	t.Helper()
	scope, err := config.ParseScope(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return config.ScaleSet{ID: id, Scope: scope, Name: ssName, RunnerGroup: "Default", Authentication: profile}
}

// TestFactorySharesTokenCachesOnlyForTheSameInstallation verifies that
// scale sets using one App installation on one host share a single
// installation-token cache, while a different installation, App or host
// gets its own, and that key material is registered for redaction.
func TestFactorySharesTokenCachesOnlyForTheSameInstallation(t *testing.T) {
	_, pemKey := testRSAKey(t)
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "app.pem")
	if err := os.WriteFile(keyPath, pemKey, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Source: config.SourceFile,
		Authentication: map[string]config.AuthProfile{
			"personal": {Name: "personal", Type: config.AuthGitHubApp, ClientID: appClient, InstallationID: 1, PrivateKeyFile: keyPath},
			"same":     {Name: "same", Type: config.AuthGitHubApp, ClientID: appClient, InstallationID: 1, PrivateKeyFile: keyPath},
			"org":      {Name: "org", Type: config.AuthGitHubApp, ClientID: appClient, InstallationID: 2, PrivateKeyFile: keyPath},
			"ghes":     {Name: "ghes", Type: config.AuthGitHubApp, ClientID: appClient, InstallationID: 1, PrivateKeyFile: keyPath},
		},
	}
	registry := security.NewSecretRegistry()
	f := NewFactory("inst", registry)
	build := func(ss config.ScaleSet) *Client {
		t.Helper()
		c, err := f.Client(cfg, ss)
		if err != nil {
			t.Fatalf("%s: %v", ss.ID, err)
		}
		if c.ScaleSet().ID != ss.ID {
			t.Fatalf("client bound to %q, want %q", c.ScaleSet().ID, ss.ID)
		}
		return c
	}
	a := build(scaleSetFor(t, "repo-a", "https://github.com/me/a", "personal"))
	b := build(scaleSetFor(t, "repo-b", "https://github.com/me/b", "personal"))
	build(scaleSetFor(t, "repo-c", "https://github.com/me/c", "same"))
	if got := f.TokenCaches(); got != 1 {
		t.Fatalf("token caches = %d, want 1 shared by one installation on one host", got)
	}
	if a.runners.tokens != b.runners.tokens {
		t.Fatal("scale sets of one installation do not share the token cache")
	}
	if a.runners.scope == b.runners.scope {
		t.Fatal("scale sets share a REST scope")
	}
	org := build(scaleSetFor(t, "org", "https://github.com/acme", "org"))
	ghes := build(scaleSetFor(t, "ghes", "https://ghe.example.com/me/a", "ghes"))
	if got := f.TokenCaches(); got != 3 {
		t.Fatalf("token caches = %d, want separate caches per installation and per host", got)
	}
	if org.runners.tokens == a.runners.tokens || ghes.runners.tokens == a.runners.tokens {
		t.Fatal("token cache shared across installations or hosts")
	}
	if ghes.runners.apiBase != "https://ghe.example.com/api/v3" {
		t.Fatalf("GHES API base = %q", ghes.runners.apiBase)
	}
	if out := registry.Redact("key: " + string(pemKey)); strings.Contains(out, string(pemKey)) {
		t.Fatal("private key material is not registered for redaction")
	}
}

func TestFactoryRejectsPATOutsideLegacyMode(t *testing.T) {
	dir := t.TempDir()
	tok := filepath.Join(dir, "pat")
	if err := os.WriteFile(tok, []byte("ghp_x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Source:         config.SourceFile,
		AllowPATAuth:   true,
		Authentication: map[string]config.AuthProfile{"pat": {Name: "pat", Type: config.AuthPersonalAccessToken, TokenFile: tok}},
	}
	if _, err := NewFactory("i", security.NewSecretRegistry()).Client(cfg, scaleSetFor(t, "a", "https://github.com/me/a", "pat")); err == nil {
		t.Fatal("PAT accepted in file mode")
	}
}

func TestValidateScaleSetUsesScaleSetConfig(t *testing.T) {
	ss := config.ScaleSet{Name: ssName, Labels: []string{ssName, "linux"}}
	good := &scaleset.RunnerScaleSet{ID: 3, RunnerGroupID: 1, RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
		Labels: []scaleset.Label{{Name: ssName}, {Name: "linux"}}}
	if err := validateScaleSet(good, 1, ss); err != nil {
		t.Fatal(err)
	}
	drift := *good
	drift.Labels = []scaleset.Label{{Name: ssName}}
	if err := validateScaleSet(&drift, 1, ss); err == nil || !strings.Contains(err.Error(), "missing expected label") {
		t.Fatalf("label drift = %v", err)
	}
	update := *good
	update.RunnerSetting.DisableUpdate = false
	if err := validateScaleSet(&update, 1, ss); err == nil {
		t.Fatal("scale set allowing runner updates adopted")
	}
	if err := validateScaleSet(good, 2, ss); err == nil {
		t.Fatal("scale set of another runner group adopted")
	}
}
