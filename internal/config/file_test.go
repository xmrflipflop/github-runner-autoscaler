package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	personalProfile = "personal-github-app"
	alreadyDefined  = "already defined"
	oneDocument     = "exactly one YAML document"
)

// testKeyPEM returns a freshly generated PKCS#8 private key in PEM form, so
// no key material is committed.
func testKeyPEM(t *testing.T) []byte {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

// fileFixture writes two private keys and returns the directory and the
// infrastructure environment for file mode.
func fileFixture(t *testing.T) (string, Env) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"github-app.pem", "organisation-app.pem"} {
		if err := os.WriteFile(filepath.Join(dir, name), testKeyPEM(t), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, Env{
		"RUNNER_IMAGE": digestImage,
	}
}

// loadYAML writes doc (with KEYDIR replaced by the key directory) as the
// configuration file and loads it.
func loadYAML(t *testing.T, doc string, mutate ...func(Env)) (*Config, error) {
	t.Helper()
	dir, env := fileFixture(t)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(doc, "KEYDIR", dir)), 0o600); err != nil {
		t.Fatal(err)
	}
	env["CONFIG_FILE"] = path
	for _, m := range mutate {
		m(env)
	}
	return Load(env)
}

// specExample is the configuration from the feature specification.
const specExample = `
version: 1

global:
  max_runners: 4
  max_concurrent_provisioning: 2
  scheduling: round-robin

defaults:
  authentication: personal-github-app
  runner_group: Default
  min_idle_runners: 0
  max_runners: 2
  max_concurrent_provisioning: 2
  registration_timeout: 5m
  idle_timeout: 10m
  max_lifetime: 6h

authentication:
  personal-github-app:
    type: github-app
    client_id: "Iv1.personal"
    installation_id: 12345678
    private_key_file: KEYDIR/github-app.pem
  organisation-github-app:
    type: github-app
    client_id: "Iv1.organisation"
    installation_id: 87654321
    private_key_file: KEYDIR/organisation-app.pem

scale_sets:
  - id: repo-a
    github_url: https://github.com/xmrflipflop/repo-a
    name: docker-ci
    labels: [docker-ci]
    max_runners: 3
  - id: repo-b
    github_url: https://github.com/xmrflipflop/repo-b
    name: docker-ci
    labels: [docker-ci]
  - id: repo-c
    github_url: https://github.com/xmrflipflop/repo-c
    name: docker-ci
    labels: [docker-ci]
    max_runners: 1
  - id: organisation-ci
    github_url: https://github.com/example-organisation
    authentication: organisation-github-app
    name: organisation-ci
    labels: [organisation-ci]
    max_runners: 2
`

func TestFileSpecExample(t *testing.T) {
	cfg, err := loadYAML(t, specExample)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Source != SourceFile {
		t.Fatalf("source = %q", cfg.Source)
	}
	if cfg.Global != (Global{MaxRunners: 4, MaxConcurrentProvisioning: 2, Scheduling: SchedulingRoundRobin, MaxProbeSlots: DefaultMaxProbeSlots}) {
		t.Fatalf("global = %+v", cfg.Global)
	}
	want := map[string]struct {
		max    int
		auth   string
		origin string
	}{
		"repo-a":          {3, personalProfile, OriginScaleSet},
		"repo-b":          {2, personalProfile, OriginDefaults},
		"repo-c":          {1, personalProfile, OriginScaleSet},
		"organisation-ci": {2, "organisation-github-app", OriginScaleSet},
	}
	if len(cfg.ScaleSets) != len(want) {
		t.Fatalf("scale sets = %d", len(cfg.ScaleSets))
	}
	for _, s := range cfg.ScaleSets {
		w := want[s.ID]
		if s.MaxRunners != w.max || s.Authentication != w.auth || s.Origins["max_runners"] != w.origin {
			t.Errorf("%s: max=%d auth=%q origin=%q, want %+v", s.ID, s.MaxRunners, s.Authentication, s.Origins["max_runners"], w)
		}
		if s.RegistrationTimeout != 5*time.Minute || s.IdleTimeout != 10*time.Minute || s.MaxLifetime != 6*time.Hour {
			t.Errorf("%s: timeouts not inherited: %s %s %s", s.ID, s.RegistrationTimeout, s.IdleTimeout, s.MaxLifetime)
		}
		if s.AdoptLegacyRunners {
			t.Errorf("%s: adopts legacy runners without opting in", s.ID)
		}
	}
	org, _ := cfg.ScaleSet("organisation-ci")
	if org.Scope.IsRepository() || org.Scope.Owner != "example-organisation" {
		t.Errorf("organisation scope = %+v", org.Scope)
	}
	// Three scale sets reuse one profile.
	used := 0
	for _, s := range cfg.ScaleSets {
		if s.Authentication == personalProfile {
			used++
		}
	}
	if used != 3 {
		t.Fatalf("profile reuse: %d scale sets use personal-github-app, want 3", used)
	}
}

// TestFileAdmissionProbeBudget verifies global.admission.max_probe_slots:
// default 1, explicit 0 (strict) honoured.
func TestFileAdmissionProbeBudget(t *testing.T) {
	cfg, err := loadYAML(t, minimal)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Global.MaxProbeSlots != DefaultMaxProbeSlots {
		t.Fatalf("default max_probe_slots = %d", cfg.Global.MaxProbeSlots)
	}
	cfg, err = loadYAML(t, strings.Replace(minimal, "  max_runners: 4\n", "  max_runners: 4\n  admission:\n    max_probe_slots: 0\n", 1))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Global.MaxProbeSlots != 0 {
		t.Fatalf("explicit max_probe_slots 0 = %d", cfg.Global.MaxProbeSlots)
	}
}

func TestFileInheritanceAndExplicitZero(t *testing.T) {
	cfg, err := loadYAML(t, `
version: 1
global: {max_runners: 4}
defaults:
  authentication: app
  min_idle_runners: 1
  max_runners: 2
authentication:
  app: {type: github-app, client_id: c, installation_id: 1, private_key_file: KEYDIR/github-app.pem}
scale_sets:
  - id: drained
    github_url: https://github.com/o/a
    name: ci
    max_runners: 0
    min_idle_runners: 0
  - id: inherits
    github_url: https://github.com/o/b
    name: ci
  - id: builtin
    github_url: https://github.com/o/c
    name: ci
    min_idle_runners: 0
    idle_timeout: 1m
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	drained, _ := cfg.ScaleSet("drained")
	if drained.MaxRunners != 0 || drained.MinIdleRunners != 0 || drained.Origins["max_runners"] != OriginScaleSet {
		t.Errorf("explicit zero not preserved: %+v", drained)
	}
	inherits, _ := cfg.ScaleSet("inherits")
	if inherits.MaxRunners != 2 || inherits.MinIdleRunners != 1 || inherits.Origins["min_idle_runners"] != OriginDefaults {
		t.Errorf("defaults not inherited: %+v", inherits)
	}
	if inherits.RunnerGroup != "Default" || inherits.Origins["runner_group"] != OriginBuiltIn {
		t.Errorf("built-in runner group not applied: %q (%s)", inherits.RunnerGroup, inherits.Origins["runner_group"])
	}
	if inherits.MaxConcurrentProvisioning != 2 || cfg.Global.MaxConcurrentProvisioning != 2 {
		t.Errorf("built-in concurrency = %d / %d", inherits.MaxConcurrentProvisioning, cfg.Global.MaxConcurrentProvisioning)
	}
	b, _ := cfg.ScaleSet("builtin")
	if b.IdleTimeout != time.Minute || b.MaxLifetime != 6*time.Hour || b.MinIdleRunners != 0 {
		t.Errorf("override/built-in mix wrong: %+v", b)
	}
	// Without defaults.max_runners or a scale set value the scale set may
	// use the whole global capacity.
	cfg, err = loadYAML(t, `
version: 1
global: {max_runners: 5}
authentication:
  app: {type: github-app, client_id: c, installation_id: 1, private_key_file: KEYDIR/github-app.pem}
scale_sets:
  - {id: only, github_url: "https://github.com/o/a", name: ci, authentication: app}
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if s := cfg.ScaleSets[0]; s.MaxRunners != 5 || s.Origins["max_runners"] != OriginBuiltIn {
		t.Errorf("unset max_runners = %d (%s), want the global limit", s.MaxRunners, s.Origins["max_runners"])
	}
}

// minimal is a valid configuration that rejection cases mutate.
const minimal = `
version: 1
global:
  max_runners: 4
defaults:
  authentication: app
authentication:
  app:
    type: github-app
    client_id: c
    installation_id: 1
    private_key_file: KEYDIR/github-app.pem
scale_sets:
  - id: a
    github_url: https://github.com/o/a
    name: ci
  - id: b
    github_url: https://github.com/o/b
    name: ci
`

func TestFileRejections(t *testing.T) {
	if _, err := loadYAML(t, minimal); err != nil {
		t.Fatalf("baseline rejected: %v", err)
	}
	cases := []struct {
		name    string
		doc     string
		env     func(Env)
		wantErr string
	}{
		{"unknown top-level field", minimal + "extra: 1\n", nil, "field extra not found"},
		{"unknown scale set field", strings.Replace(minimal, "    name: ci\n  - id: b", "    name: ci\n    max_runner: 3\n  - id: b", 1), nil, "field max_runner not found"},
		{"unknown auth field", strings.Replace(minimal, "    client_id: c\n", "    client_id: c\n    token: x\n", 1), nil, "field token not found"},
		{"unknown global field", strings.Replace(minimal, "  max_runners: 4\n", "  max_runners: 4\n  priority: 1\n", 1), nil, "field priority not found"},
		{"duplicate top-level key", minimal + "version: 1\n", nil, alreadyDefined},
		{"duplicate scale set key", strings.Replace(minimal, "    name: ci\n  - id: b", "    name: ci\n    name: other\n  - id: b", 1), nil, alreadyDefined},
		{"duplicate profile name", strings.Replace(minimal, "scale_sets:", "  app:\n    type: github-app\nscale_sets:", 1), nil, alreadyDefined},
		{"unsupported version", strings.Replace(minimal, "version: 1", "version: 2", 1), nil, "unsupported configuration version 2"},
		{"missing version", strings.Replace(minimal, "version: 1\n", "", 1), nil, "version is required"},
		{"two documents", minimal + "---\nversion: 1\n", nil, oneDocument},
		{"empty file", "", nil, "empty"},
		{"no scale sets", strings.Split(minimal, "scale_sets:")[0], nil, "at least one scale set"},
		{"missing global max", strings.Replace(minimal, "global:\n  max_runners: 4\n", "", 1), nil, "global.max_runners is required"},
		{"zero global max", strings.Replace(minimal, "max_runners: 4", "max_runners: 0", 1), nil, "global.max_runners must be > 0"},
		{"negative probe budget", strings.Replace(minimal, "  max_runners: 4\n", "  max_runners: 4\n  admission:\n    max_probe_slots: -1\n", 1), nil, "max_probe_slots must be >= 0"},
		{"probe budget above global", strings.Replace(minimal, "  max_runners: 4\n", "  max_runners: 4\n  admission:\n    max_probe_slots: 5\n", 1), nil, "must not exceed global.max_runners"},
		{"unknown admission field", strings.Replace(minimal, "  max_runners: 4\n", "  max_runners: 4\n  admission:\n    probes: 1\n", 1), nil, "field probes not found"},
		{"unsupported scheduling", strings.Replace(minimal, "  max_runners: 4\n", "  max_runners: 4\n  scheduling: weighted\n", 1), nil, "global.scheduling"},
		{"duplicate id", strings.Replace(minimal, "id: b", "id: a", 1), nil, `duplicate scale set id "a"`},
		{"invalid id", strings.Replace(minimal, "id: b", "id: Repo_B", 1), nil, "id must be"},
		{"id too long", strings.Replace(minimal, "id: b", "id: "+strings.Repeat("x", 41), 1), nil, "id must be"},
		{"missing id", strings.Replace(minimal, "  - id: b\n", "  - labels: [x]\n", 1), nil, "id is required"},
		{"duplicate remote identity after normalisation", strings.Replace(minimal, "https://github.com/o/b", "https://WWW.GitHub.com/O/A/", 1), nil, "both manage the remote scale set"},
		{"duplicate remote identity name case", strings.Replace(strings.Replace(minimal, "https://github.com/o/b", "https://github.com/o/a", 1), "name: ci\n  - id: b", "name: ci\n  - id: b", 1) + "", nil, "both manage the remote scale set"},
		{"missing auth reference", strings.Replace(minimal, "authentication: app", "authentication: nope", 1), nil, `authentication profile "nope" is not defined`},
		{"no authentication at all", strings.Replace(minimal, "defaults:\n  authentication: app\n", "", 1), nil, "no authentication profile"},
		{"unsupported auth type", strings.Replace(minimal, "type: github-app", "type: oauth", 1), nil, `unsupported type "oauth"`},
		{"missing key file", strings.Replace(minimal, "KEYDIR/github-app.pem", "KEYDIR/missing.pem", 1), nil, "cannot read private key file"},
		{"missing installation id", strings.Replace(minimal, "    installation_id: 1\n", "", 1), nil, "installation_id must be a positive integer"},
		{"http url", strings.Replace(minimal, "https://github.com/o/b", "http://github.com/o/b", 1), nil, "scheme must be https"},
		{"enterprise url", strings.Replace(minimal, "https://github.com/o/b", "https://github.com/enterprises/acme", 1), nil, "enterprise-level runner registration is not supported"},
		{"deep url", strings.Replace(minimal, "https://github.com/o/b", "https://github.com/o/b/c", 1), nil, "path must name"},
		{"url with query", strings.Replace(minimal, "https://github.com/o/b", "https://github.com/o/b?x=1", 1), nil, "query"},
		{"negative max", strings.Replace(minimal, "    name: ci\n  - id: b", "    name: ci\n    max_runners: -1\n  - id: b", 1), nil, "max_runners must be >= 0"},
		{"min idle above max", strings.Replace(minimal, "    name: ci\n  - id: b", "    name: ci\n    max_runners: 1\n    min_idle_runners: 2\n  - id: b", 1), nil, "must not exceed max_runners"},
		{"global min idle above global", strings.Replace(minimal, "defaults:\n", "defaults:\n  min_idle_runners: 3\n", 1), nil, "sum of min_idle_runners"},
		{"zero concurrency", strings.Replace(minimal, "defaults:\n", "defaults:\n  max_concurrent_provisioning: 0\n", 1), nil, "max_concurrent_provisioning must be > 0"},
		{"zero timeout", strings.Replace(minimal, "defaults:\n", "defaults:\n  idle_timeout: 0s\n", 1), nil, "idle_timeout must be > 0"},
		{"bare number timeout", strings.Replace(minimal, "defaults:\n", "defaults:\n  max_lifetime: 300\n", 1), nil, "duration must be a string"},
		{"unparsable timeout", strings.Replace(minimal, "defaults:\n", "defaults:\n  registration_timeout: soon\n", 1), nil, "invalid duration"},
		{"duplicate label", strings.Replace(minimal, "    name: ci\n  - id: b", "    name: ci\n    labels: [x, x]\n  - id: b", 1), nil, `duplicate label "x"`},
		{"two legacy adopters", strings.ReplaceAll(minimal, "    name: ci\n", "    name: ci\n    adopt_legacy_runners: true\n"), nil, "adopt_legacy_runners may be set on at most one"},
		{"profile across hosts", strings.Replace(minimal, "https://github.com/o/b", "https://ghe.example.com/o/b", 1), nil, "used for different GitHub hosts"},
		{"legacy variable conflict", minimal, func(e Env) { e["GITHUB_URL"] = "https://github.com/o/a"; e["MAX_RUNNERS"] = "3" }, "GITHUB_URL, MAX_RUNNERS"},
		{"legacy timeout conflict", minimal, func(e Env) { e["RUNNER_IDLE_TIMEOUT"] = "5m" }, "RUNNER_IDLE_TIMEOUT"},
		{"PAT opt-in with file", minimal, func(e Env) { e["ALLOW_PAT_AUTH"] = "true" }, "ALLOW_PAT_AUTH=true is not supported with CONFIG_FILE"},
		{"infrastructure still validated", minimal, func(e Env) { e["RUNNER_IMAGE"] = tagImage }, "digest"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mutate []func(Env)
			if tc.env != nil {
				mutate = append(mutate, tc.env)
			}
			_, err := loadYAML(t, tc.doc, mutate...)
			if err == nil {
				t.Fatalf("expected error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestFileAllowsIdenticalNamesInDifferentScopes(t *testing.T) {
	cfg, err := loadYAML(t, minimal)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ScaleSets[0].Name != cfg.ScaleSets[1].Name {
		t.Fatal("fixture must use identical names")
	}
	if cfg.ScaleSets[0].RemoteIdentity() == cfg.ScaleSets[1].RemoteIdentity() {
		t.Fatal("identical names in different repositories must be distinct remote identities")
	}
}

func TestFileUnreadable(t *testing.T) {
	_, env := fileFixture(t)
	env["CONFIG_FILE"] = filepath.Join(t.TempDir(), "absent.yaml")
	if _, err := Load(env); err == nil || !strings.Contains(err.Error(), "cannot read configuration file") {
		t.Fatalf("err = %v", err)
	}
}

func TestFileSanitisedShowsEffectiveConfigWithoutSecrets(t *testing.T) {
	cfg, err := loadYAML(t, specExample)
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(cfg.Sanitised())
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	if strings.Contains(text, "PRIVATE KEY") {
		t.Fatal("sanitised output contains private key material")
	}
	for _, want := range []string{
		`"source":"file"`,
		`"max_runners":4`,
		`"sum_of_scale_set_max_runners":8`,
		`"scale_set_limits_exceed_global":true`,
		`"id":"repo-b"`,
		`"max_runners":"defaults"`,
		`"used_by":["repo-a","repo-b","repo-c"]`,
		`"private_key_file":`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("sanitised output lacks %s:\n%s", want, text)
		}
	}
}

func TestParseScopeNormalisation(t *testing.T) {
	cases := map[string]string{
		"https://github.com/Owner/Repo":      repoURL,
		"https://GitHub.com/owner/repo/":     repoURL,
		"https://www.github.com/owner/repo":  repoURL,
		"https://github.com:443/owner":       "https://github.com/owner",
		"https://ghe.example.com:8443/o/r":   "https://ghe.example.com:8443/o/r",
		"https://acme.ghe.com/org":           "https://acme.ghe.com/org",
		"  https://github.com/owner/repo  ":  repoURL,
		"https://github.com//owner/repo":     repoURL,
		"https://github.com/owner//repo":     "",
		"https://github.com/owner/repo/tree": "",
		"https://github.com/":                "",
		"https://user@github.com/o":          "",
	}
	for in, wantKey := range cases {
		s, err := ParseScope(in)
		if wantKey == "" {
			if err == nil {
				t.Errorf("ParseScope(%q) accepted, want rejection", in)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseScope(%q): %v", in, err)
			continue
		}
		if s.Key() != wantKey {
			t.Errorf("ParseScope(%q).Key() = %q, want %q", in, s.Key(), wantKey)
		}
	}
}

// TestFileYAMLDecodingSemantics pins how the YAML library decodes the
// configuration schema, so a parser upgrade cannot silently change accepted
// values. Every expectation was verified identical under go.yaml.in/yaml v3
// and v4, except a fractional number for an integer field: v3 truncated
// "2.5" to 2, v4 rejects it.
func TestFileYAMLDecodingSemantics(t *testing.T) {
	intp := func(fc *fileConfig) *int { return fc.Global.MaxRunners }
	accepted := []struct {
		name string
		doc  string
		get  func(*fileConfig) any
		want any
	}{
		{"decimal", "global:\n  max_runners: 10\n", func(fc *fileConfig) any { return *intp(fc) }, 10},
		{"leading zero is octal", "global:\n  max_runners: 010\n", func(fc *fileConfig) any { return *intp(fc) }, 8},
		{"0o octal", "global:\n  max_runners: 0o10\n", func(fc *fileConfig) any { return *intp(fc) }, 8},
		{"hex", "global:\n  max_runners: 0x10\n", func(fc *fileConfig) any { return *intp(fc) }, 16},
		{"underscores", "global:\n  max_runners: 1_0\n", func(fc *fileConfig) any { return *intp(fc) }, 10},
		{"integral float", "global:\n  max_runners: 2.0\n", func(fc *fileConfig) any { return *intp(fc) }, 2},
		{"explicit zero is set", "global:\n  max_runners: 0\n", func(fc *fileConfig) any { return *intp(fc) }, 0},
		{"null is omitted", "global:\n  max_runners: null\n", func(fc *fileConfig) any { return intp(fc) == nil }, true},
		{"tilde is omitted", "global:\n  max_runners: ~\n", func(fc *fileConfig) any { return intp(fc) == nil }, true},
		{"empty value is omitted", "global:\n  max_runners:\n", func(fc *fileConfig) any { return intp(fc) == nil }, true},
		{"bool yes", "scale_sets:\n  - id: a\n    adopt_legacy_runners: yes\n", func(fc *fileConfig) any { return *fc.ScaleSets[0].AdoptLegacyRunners }, true},
		{"bool on", "scale_sets:\n  - id: a\n    adopt_legacy_runners: on\n", func(fc *fileConfig) any { return *fc.ScaleSets[0].AdoptLegacyRunners }, true},
		{"bool False", "scale_sets:\n  - id: a\n    adopt_legacy_runners: False\n", func(fc *fileConfig) any { return *fc.ScaleSets[0].AdoptLegacyRunners }, false},
		{"number as string field", "global:\n  scheduling: 5\n", func(fc *fileConfig) any { return *fc.Global.Scheduling }, "5"},
		{"plain duration", "defaults:\n  max_lifetime: 5m\n", func(fc *fileConfig) any { return fc.Defaults.MaxLifetime.d }, 5 * time.Minute},
		{"quoted duration", "defaults:\n  max_lifetime: \"6h\"\n", func(fc *fileConfig) any { return fc.Defaults.MaxLifetime.d }, 6 * time.Hour},
		{"alias", "global:\n  max_runners: &n 3\ndefaults:\n  max_runners: *n\n", func(fc *fileConfig) any { return *fc.Defaults.MaxRunners }, 3},
		{"merge key", "global: &g\n  max_runners: 3\ndefaults:\n  <<: *g\n", func(fc *fileConfig) any { return *fc.Defaults.MaxRunners }, 3},
		{"explicit key overrides merge key", "global: &g\n  max_runners: 3\ndefaults:\n  <<: *g\n  max_runners: 4\n", func(fc *fileConfig) any { return *fc.Defaults.MaxRunners }, 4},
		{"byte order mark", "\ufeffversion: 1\n", func(fc *fileConfig) any { return *fc.Version }, 1},
		{"explicit document start", "---\nversion: 1\n", func(fc *fileConfig) any { return *fc.Version }, 1},
		{"labels", "scale_sets:\n  - id: a\n    labels: [gpu, \"x86\"]\n", func(fc *fileConfig) any { return strings.Join(fc.ScaleSets[0].Labels, ",") }, "gpu,x86"},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			fc, err := decodeFile([]byte(tc.doc))
			if err != nil {
				t.Fatalf("rejected: %v", err)
			}
			if got := tc.get(fc); got != tc.want {
				t.Fatalf("decoded %v (%T), want %v (%T)", got, got, tc.want, tc.want)
			}
		})
	}

	rejected := []struct {
		name, doc, wantErr string
	}{
		{"unknown field", "versio: 1\n", "line 1: field versio not found"},
		{"unknown nested field", "global:\n  max_runner: 1\n", "line 2: field max_runner not found"},
		{"duplicate key", "version: 1\nversion: 2\n", `line 2: mapping key "version" already defined at line 1`},
		{"duplicate nested key", "global:\n  max_runners: 1\n  max_runners: 2\n", `line 3: mapping key "max_runners" already defined at line 2`},
		{"quoted number for int", "global:\n  max_runners: \"4\"\n", "line 2: cannot construct !!str `4` into int"},
		{"fractional number for int", "global:\n  max_runners: 2.5\n", "line 2: cannot construct !!float `2.5` into int"},
		{"quoted bool for bool", "scale_sets:\n  - id: a\n    adopt_legacy_runners: \"true\"\n", "line 3:"},
		{"scalar for list", "scale_sets:\n  - id: a\n    labels: x\n", "line 3:"},
		{"list for mapping", "global: [1]\n", "line 1:"},
		{"bare number duration", "defaults:\n  max_lifetime: 300\n", `line 2: duration must be a string such as "5m" or "6h"`},
		{"tagged number duration", "defaults:\n  max_lifetime: !!str 300\n", `line 2: invalid duration "300"`},
		{"invalid duration", "defaults:\n  max_lifetime: 5x\n", `line 2: invalid duration "5x"`},
		{"empty", "", "configuration file is empty"},
		{"comments only", "# nothing\n", "configuration file is empty"},
		{"two documents", "version: 1\n---\nversion: 1\n", oneDocument},
		{"invalid second document", "version: 1\n---\n: : :\n", oneDocument},
		{"syntax error", "global: {max_runners: 1\n", ""},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeFile([]byte(tc.doc))
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), "line 2: line 2") {
				t.Fatalf("line number repeated: %q", err)
			}
		})
	}
}
