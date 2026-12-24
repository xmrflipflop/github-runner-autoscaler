package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Shared Docker host fixtures used across validation tests.
const (
	plainTCP = "tcp://docker:2375"
	tlsHost  = "tls://docker:2376"
)

func validEnv(t *testing.T) Env {
	t.Helper()
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "github-app.pem")
	// A real PKCS8 ED25519 private key so PEM validation passes.
	pemData := []byte(`-----BEGIN PRIVATE KEY-----
MC4CAQAwBQYDK2VwBCIEIBtFesZ2NhWFDPd2Kg74YW2XKNcGWncwLqH+IPbStiCH
-----END PRIVATE KEY-----
`)
	if err := os.WriteFile(keyPath, pemData, 0o600); err != nil {
		t.Fatal(err)
	}
	return Env{
		"GITHUB_URL":                  "https://github.com/example/repo",
		"GITHUB_APP_CLIENT_ID":        "Iv1.example",
		"GITHUB_APP_INSTALLATION_ID":  "42",
		"GITHUB_APP_PRIVATE_KEY_FILE": keyPath,
		"RUNNER_IMAGE":                "ghcr.io/actions/actions-runner@sha256:0000000000000000000000000000000000000000000000000000000000000000",
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(validEnv(t))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ScaleSetName != "docker-ci" {
		t.Errorf("ScaleSetName = %q, want docker-ci", cfg.ScaleSetName)
	}
	if cfg.MinIdleRunners != 0 {
		t.Errorf("MinIdleRunners = %d, want 0", cfg.MinIdleRunners)
	}
	if cfg.MaxRunners != 2 {
		t.Errorf("MaxRunners = %d, want 2", cfg.MaxRunners)
	}
	if !cfg.RequireRootlessDocker {
		t.Error("RequireRootlessDocker = false, want true")
	}
	if !cfg.RequireRunnerImageDigest {
		t.Error("RequireRunnerImageDigest = false, want true")
	}
	if cfg.AllowPATAuth {
		t.Error("AllowPATAuth = true, want false")
	}
	if cfg.DockerHost != "unix:///run/ci-docker/docker.sock" {
		t.Errorf("DockerHost = %q", cfg.DockerHost)
	}
	if cfg.RunnerResourceLimitMode != LimitModeAggregate {
		t.Errorf("limit mode = %q, want aggregate", cfg.RunnerResourceLimitMode)
	}
}

func TestLoadValidationFailures(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(Env)
		wantErr string
	}{
		{"missing URL", func(e Env) { delete(e, "GITHUB_URL") }, "GITHUB_URL is required"},
		{"http scheme rejected", func(e Env) { e["GITHUB_URL"] = "http://github.com/o/r" }, "https"},
		{"no credentials", func(e Env) {
			delete(e, "GITHUB_APP_CLIENT_ID")
			delete(e, "GITHUB_APP_INSTALLATION_ID")
			delete(e, "GITHUB_APP_PRIVATE_KEY_FILE")
		}, "authentication requires"},
		{"missing installation id", func(e Env) { delete(e, "GITHUB_APP_INSTALLATION_ID") }, "GITHUB_APP_INSTALLATION_ID"},
		{"missing key file", func(e Env) { delete(e, "GITHUB_APP_PRIVATE_KEY_FILE") }, "GITHUB_APP_PRIVATE_KEY_FILE"},
		{"key file unreadable", func(e Env) { e["GITHUB_APP_PRIVATE_KEY_FILE"] = "/nonexistent/key.pem" }, "cannot read"},
		{"PAT without opt-in", func(e Env) {
			e["GITHUB_APP_TOKEN_FILE"] = "/run/secrets/pat"
			delete(e, "GITHUB_APP_CLIENT_ID")
			delete(e, "GITHUB_APP_INSTALLATION_ID")
			delete(e, "GITHUB_APP_PRIVATE_KEY_FILE")
		}, "ALLOW_PAT_AUTH"},
		{"tag runner image rejected", func(e Env) { e["RUNNER_IMAGE"] = "ghcr.io/actions/actions-runner:latest" }, "digest"},
		{"negative max runners", func(e Env) { e["MAX_RUNNERS"] = "-1" }, "MAX_RUNNERS"},
		{"min above max", func(e Env) { e["MIN_IDLE_RUNNERS"] = "5"; e["MAX_RUNNERS"] = "2" }, "MIN_IDLE_RUNNERS"},
		{"tcp docker host rejected", func(e Env) { e["DOCKER_HOST"] = plainTCP }, "DOCKER_TLS_VERIFY"},
		{"tls host without verify rejected", func(e Env) { e["DOCKER_HOST"] = tlsHost }, "DOCKER_TLS_VERIFY"},
		{"strict mode without limits", func(e Env) { e["RUNNER_RESOURCE_LIMIT_MODE"] = "strict" }, "strict requires"},
		{"invalid limit mode", func(e Env) { e["RUNNER_RESOURCE_LIMIT_MODE"] = "whatever" }, "RUNNER_RESOURCE_LIMIT_MODE"},
		{"negative runner memory", func(e Env) { e["RUNNER_MEMORY_MIB"] = "-5" }, "must not be negative"},
		{"invalid log level", func(e Env) { e["LOG_LEVEL"] = "loud" }, "LOG_LEVEL"},
		{"provisioning above max", func(e Env) { e["MAX_CONCURRENT_PROVISIONING"] = "9" }, "MAX_CONCURRENT_PROVISIONING"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := validEnv(t)
			tc.mutate(env)
			_, err := Load(env)
			if err == nil {
				t.Fatalf("expected error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestLoadStrictModeWithLimits(t *testing.T) {
	env := validEnv(t)
	env["RUNNER_RESOURCE_LIMIT_MODE"] = "strict"
	env["RUNNER_MEMORY_MIB"] = "2048"
	env["RUNNER_NANO_CPUS"] = "1000000000"
	env["RUNNER_PIDS_LIMIT"] = "256"
	cfg, err := Load(env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RunnerResourceLimitMode != LimitModeStrict {
		t.Errorf("mode = %q", cfg.RunnerResourceLimitMode)
	}
	if cfg.RunnerMemoryMiB != 2048 {
		t.Errorf("memory = %d", cfg.RunnerMemoryMiB)
	}
}

func TestPATOptIn(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "pat")
	if err := os.WriteFile(tokenPath, []byte("ghp_example"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := validEnv(t)
	delete(env, "GITHUB_APP_CLIENT_ID")
	delete(env, "GITHUB_APP_INSTALLATION_ID")
	delete(env, "GITHUB_APP_PRIVATE_KEY_FILE")
	env["ALLOW_PAT_AUTH"] = "true"
	env["GITHUB_APP_TOKEN_FILE"] = tokenPath

	cfg, err := Load(env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.AllowPATAuth {
		t.Error("AllowPATAuth not set")
	}
}

func TestHasDigest(t *testing.T) {
	cases := map[string]bool{
		"ghcr.io/actions/actions-runner@sha256:0000000000000000000000000000000000000000000000000000000000000000": true,
		"ghcr.io/actions/actions-runner:latest":     false,
		"ghcr.io/actions/actions-runner":            false,
		"ghcr.io/actions/actions-runner@sha256:xyz": false,
		"ghcr.io/actions/actions-runner@sha512:0000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000": false,
	}
	for image, want := range cases {
		if got := hasDigest(image); got != want {
			t.Errorf("hasDigest(%q) = %v, want %v", image, got, want)
		}
	}
}

func TestValidateDockerHost(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"ca.pem", "cert.pem", "key.pem"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		host     string
		verify   string
		certPath string
		want     bool
	}{
		{"unix:///run/ci-docker/docker.sock", "", "", true},
		{"unix:///custom/path.sock", "", "", true},
		{tlsHost, "1", dir, true},
		{"tcp://docker:2376", "1", dir, true},
		{plainTCP, "", "", false},             // plaintext rejected
		{plainTCP, "1", "", false},            // no cert path
		{"tcp4://docker:2375", "", "", false}, // plaintext rejected
		{tlsHost, "", "", false},              // no verify
		{tlsHost, "1", "/nonexistent", false}, // missing certs
		{"ssh://user@host", "", "", false},
		{"", "", "", false},
	}
	for _, tc := range cases {
		err := validateDockerHost(tc.host, tc.verify, tc.certPath)
		if (err == nil) != tc.want {
			t.Errorf("validateDockerHost(%q, verify=%q, certs=%q) err=%v, want allowed=%v", tc.host, tc.verify, tc.certPath, err, tc.want)
		}
	}
}

func TestSanitisedOmitsSecrets(t *testing.T) {
	cfg, err := Load(validEnv(t))
	if err != nil {
		t.Fatal(err)
	}
	sanitised := cfg.Sanitised()
	for key, value := range sanitised {
		if strings.Contains(strings.ToLower(key), "private_key") || strings.Contains(strings.ToLower(key), "token") && key != "pat_auth_enabled" {
			t.Errorf("sanitised output contains secret key %q", key)
		}
		_ = value
	}
	if _, ok := sanitised["github_app_private_key"]; ok {
		t.Error("private key path present in sanitised output; expected only non-secret fields")
	}
}
