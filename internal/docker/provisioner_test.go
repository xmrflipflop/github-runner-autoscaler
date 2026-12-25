package docker

import (
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/system"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
)

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	return &config.Config{
		RunnerImage:              "ghcr.io/actions/actions-runner@sha256:0000000000000000000000000000000000000000000000000000000000000000",
		ControllerInst:           "test-instance",
		RunnerResourceLimitMode:  config.LimitModeAggregate,
		RequireRootlessDocker:    true,
		RequireRunnerImageDigest: true,
		DockerHost:               "unix:///run/ci-docker/docker.sock",
	}
}

func newTestProvisioner(cfg *config.Config) *Provisioner {
	return &Provisioner{
		cfg:      cfg,
		registry: security.NewSecretRegistry(),
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		instance: cfg.ControllerInst,
	}
}

func TestRunnerHostConfigAggregateMode(t *testing.T) {
	cfg := testConfig(t)
	p := newTestProvisioner(cfg)
	hc := p.RunnerHostConfig()

	if hc.Privileged {
		t.Error("runner must not be privileged")
	}
	if len(hc.CapAdd) != 0 {
		t.Errorf("no capabilities may be added, got %v", hc.CapAdd)
	}
	if len(hc.CapDrop) != 1 || hc.CapDrop[0] != "ALL" {
		t.Errorf("all capabilities must be dropped, got %v", hc.CapDrop)
	}
	if len(hc.SecurityOpt) != 1 || hc.SecurityOpt[0] != "no-new-privileges:true" {
		t.Errorf("no-new-privileges required, got %v", hc.SecurityOpt)
	}
	if hc.NetworkMode != container.NetworkMode("bridge") {
		t.Errorf("network mode = %q, want bridge", hc.NetworkMode)
	}
	// Use the SDK's own validity rules: the daemon rejects modes they reject
	// (e.g. PidMode "private"), so a string comparison is not evidence.
	if !hc.IpcMode.Valid() || !hc.IpcMode.IsPrivate() {
		t.Errorf("private, daemon-valid IPC namespace required, got ipc=%q", hc.IpcMode)
	}
	if !hc.PidMode.Valid() || !hc.PidMode.IsPrivate() {
		t.Errorf("private, daemon-valid PID namespace required, got pid=%q", hc.PidMode)
	}
	if hc.RestartPolicy.Name != "no" {
		t.Errorf("restart policy = %q, want no", hc.RestartPolicy.Name)
	}
	if len(hc.PortBindings) != 0 {
		t.Error("no ports may be published")
	}
	if len(hc.Binds) != 0 || len(hc.Mounts) != 0 || len(hc.Devices) != 0 {
		t.Error("no mounts or devices may be configured")
	}
	if hc.Memory != 0 || hc.NanoCPUs != 0 || hc.PidsLimit != nil {
		t.Error("aggregate mode must not apply per-runner resources")
	}
	if hc.UsernsMode == "host" || hc.UTSMode == "host" {
		t.Error("host namespaces must not be shared")
	}
}

func TestRunnerHostConfigStrictMode(t *testing.T) {
	cfg := testConfig(t)
	cfg.RunnerResourceLimitMode = config.LimitModeStrict
	cfg.RunnerMemoryMiB = 2048
	cfg.RunnerNanoCPUs = 1000000000
	cfg.RunnerPIDsLimit = 256

	p := newTestProvisioner(cfg)
	hc := p.RunnerHostConfig()

	if hc.Memory == 0 && hc.NanoCPUs == 0 && hc.PidsLimit == nil {
		t.Error("strict mode requires resource limits")
	}
	if hc.Memory != 2048*1024*1024 {
		t.Errorf("memory = %d", hc.Memory)
	}
	if hc.MemorySwap != hc.Memory {
		t.Errorf("memorySwap = %d, want %d (no swap beyond the memory limit)", hc.MemorySwap, hc.Memory)
	}
	if hc.NanoCPUs != 1000000000 {
		t.Errorf("nanoCPUs = %d", hc.NanoCPUs)
	}
	if hc.PidsLimit == nil || *hc.PidsLimit != 256 {
		t.Errorf("pids limit = %v", hc.PidsLimit)
	}
}

func TestInfoIsRootless(t *testing.T) {
	// The daemon publishes name=rootless in SecurityOptions when running
	// rootless (verified against moby daemon/info.go).
	rootless := systemInfoWithSecurityOptions("name=rootless", "name=seccomp,profile=default")
	if !infoIsRootless(rootless) {
		t.Error("expected rootless detection")
	}
	rootful := systemInfoWithSecurityOptions("name=seccomp,profile=default")
	if infoIsRootless(rootful) {
		t.Error("rootful daemon misdetected as rootless")
	}
}

func systemInfoWithSecurityOptions(opts ...string) system.Info {
	return system.Info{SecurityOptions: opts}
}

func TestVersionSupported(t *testing.T) {
	cases := map[string]bool{
		minAPIVersion: true,
		"1.41":        true,
		"1.51":        true,
		"1.52":        true,
		"1.23":        false,
		"1.53":        false,
		"2.0":         false,
	}
	for v, want := range cases {
		if got := versionSupported(v); got != want {
			t.Errorf("versionSupported(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{minAPIVersion, minAPIVersion, 0},
		{"1.25", "1.24", 1},
		{"1.24", "1.25", -1},
		{"1.30", "1.9", 1},
	}
	for _, tc := range cases {
		if got := compareVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("compareVersions(%q,%q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestRunnerEnvAllowlist(t *testing.T) {
	// The allowlist must contain exactly the variables the official runner
	// requires; adding anything else weakens isolation.
	required := map[string]bool{
		"RUNNER_MANUALLY_TRAP_SIG":                           true,
		"ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT":                 true,
		"ACTIONS_RUNNER_INPUT_JITCONFIG":                     true,
		"ACTIONS_RUNNER_RETURN_VERSION_DEPRECATED_EXIT_CODE": true,
	}
	for _, name := range RunnerEnvAllowlist {
		if !required[name] {
			t.Errorf("unexpected environment variable in allowlist: %s", name)
		}
		delete(required, name)
	}
	if len(required) != 0 {
		t.Errorf("missing required variables: %v", required)
	}
}

func TestDecodePullResponseSuccess(t *testing.T) {
	stream := `{"status":"Pulling from library/alpine","id":"latest"}
{"status":"Downloaded newer image","id":"sha256:abc"}
`
	if err := decodePullResponse(strings.NewReader(stream)); err != nil {
		t.Fatalf("expected success, got %v", err)
	}
}

func TestDecodePullResponseError(t *testing.T) {
	stream := `{"status":"Pulling from library/alpine","id":"latest"}
{"error":"unauthorized: authentication required"}
`
	err := decodePullResponse(strings.NewReader(stream))
	if err == nil {
		t.Fatal("expected pull error to be reported")
	}
	if !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("error message missing detail: %v", err)
	}
}

func TestDecodePullResponseErrorDetail(t *testing.T) {
	stream := `{"errorDetail":{"message":"manifest unknown"},"status":"error"}`
	err := decodePullResponse(strings.NewReader(stream))
	if err == nil {
		t.Fatal("expected errorDetail to be reported")
	}
	if !strings.Contains(err.Error(), "manifest unknown") {
		t.Fatalf("error message missing detail: %v", err)
	}
}

func TestDecodePullResponseMalformed(t *testing.T) {
	stream := `{"status":"ok"}
not json at all
`
	if err := decodePullResponse(strings.NewReader(stream)); err == nil {
		t.Fatal("expected malformed stream to be reported")
	}
}

func TestNewDockerClientRejectsPlaintextTCP(t *testing.T) {
	cfg := testConfig(t)
	cfg.DockerHost = "tcp://docker:2375"
	cfg.DockerTLSVerify = ""
	cfg.DockerCertPath = ""
	if _, err := newDockerClient(cfg); err == nil {
		t.Fatal("plaintext TCP must be rejected")
	}
}

func TestNewDockerClientRejectsTLSWithoutVerify(t *testing.T) {
	cfg := testConfig(t)
	cfg.DockerHost = "tls://docker:2376"
	cfg.DockerTLSVerify = ""
	cfg.DockerCertPath = ""
	if _, err := newDockerClient(cfg); err == nil {
		t.Fatal("TLS without DOCKER_TLS_VERIFY must be rejected")
	}
}

func TestNewDockerClientAcceptsUnixSocket(t *testing.T) {
	cfg := testConfig(t)
	cfg.DockerHost = "unix:///run/ci-docker/docker.sock"
	cl, err := newDockerClient(cfg)
	if err != nil {
		t.Fatalf("unix socket client construction failed: %v", err)
	}
	if err := cl.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}
}

func TestNewDockerClientTLSRequiresCerts(t *testing.T) {
	cfg := testConfig(t)
	cfg.DockerHost = "tcp://docker:2376"
	cfg.DockerTLSVerify = "1"
	cfg.DockerCertPath = ""
	if _, err := newDockerClient(cfg); err == nil {
		t.Fatal("TLS without a certificate directory must be rejected")
	}
}
