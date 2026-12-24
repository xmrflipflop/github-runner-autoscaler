// Package config implements typed, environment-based configuration for
// github-runner-autoscaler with validation that fails closed.
package config

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ResourceLimitMode selects how per-runner resource limits are enforced.
type ResourceLimitMode string

const (
	// LimitModeAggregate relies on verified outer (DinD) resource budgets.
	// Individual runners do not have independently enforced limits.
	LimitModeAggregate ResourceLimitMode = "aggregate"
	// LimitModeStrict requires per-runner cgroup enforcement via the Docker
	// API and refuses to provision when limits cannot be applied.
	LimitModeStrict ResourceLimitMode = "strict"
)

// Config is the complete typed configuration. Zero values mean "unset" and
// are filled in by Load for fields with documented defaults.
type Config struct {
	// GitHub configuration
	GitHubURL           string
	GitHubAppClientID   string
	GitHubAppInstallID  int64
	GitHubAppPrivateKey string // path to mounted PEM private key file
	PersonalAccessToken string // path to mounted PAT file; opt-in only
	AllowPATAuth        bool

	// Scale set configuration
	ScaleSetName   string
	ScaleSetLabels []string
	RunnerGroup    string
	ControllerInst string
	MinIdleRunners int
	MaxRunners     int
	MaxConcurrentP int

	// Images
	ControllerImage string
	RunnerImage     string
	DindImage       string

	// Docker API
	DockerHost            string
	RequireRootlessDocker bool

	// Docker TLS (mutual TLS for remote endpoints)
	DockerTLSVerify string // "1"/"true" enables certificate verification
	DockerCertPath  string // directory with ca.pem, cert.pem, key.pem

	// Security policy
	RequireRunnerImageDigest bool

	// Runner lifecycle
	RunnerRegistrationTimeout time.Duration
	RunnerIdleTimeout         time.Duration
	RunnerMaxLifetime         time.Duration
	ShutdownTimeout           time.Duration

	// Resource limits (aggregate mode is enforced via Compose on the daemon;
	// strict mode applies per-runner limits through the Docker API)
	DindCPUs   string
	DindMemory string
	DindPIDs   string

	ControllerCPUs   string
	ControllerMemory string
	ControllerPIDs   string

	RunnerResourceLimitMode ResourceLimitMode
	RunnerMemoryMiB         int64
	RunnerNanoCPUs          int64
	RunnerPIDsLimit         int64

	// Observability
	LogLevel    string
	LogFormat   string
	MetricsAddr string // empty disables metrics; binds loopback-only by policy
	HealthAddr  string // health endpoint address (liveness/readiness)
	StateDir    string // directory for minimal reconciliation state; empty = ephemeral
}

// Env overrides used by Load; exposed for tests.
type Env map[string]string

func (e Env) get(key string) string { return e[key] }

func (e Env) getString(key, def string) string {
	if v := strings.TrimSpace(e.get(key)); v != "" {
		return v
	}
	return def
}

func (e Env) getInt(key string, def int) (int, error) {
	v := strings.TrimSpace(e.get(key))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid integer %q", key, v)
	}
	return n, nil
}

func (e Env) getInt64(key string, def int64) (int64, error) {
	v := strings.TrimSpace(e.get(key))
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid integer %q", key, v)
	}
	return n, nil
}

func (e Env) getDuration(key string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(e.get(key))
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid duration %q", key, v)
	}
	return d, nil
}

// Load reads configuration from env (defaults to the process environment),
// applies defaults and validates. It never contacts GitHub or Docker.
func Load(env Env) (*Config, error) {
	if env == nil {
		env = fromProcess()
	}
	c := &Config{}
	var err error

	c.GitHubURL = env.getString("GITHUB_URL", "")
	c.GitHubAppClientID = env.getString("GITHUB_APP_CLIENT_ID", "")
	installID, err := env.getInt64("GITHUB_APP_INSTALLATION_ID", 0)
	if err != nil {
		return nil, err
	}
	c.GitHubAppInstallID = installID
	c.GitHubAppPrivateKey = env.getString("GITHUB_APP_PRIVATE_KEY_FILE", "")
	c.PersonalAccessToken = env.getString("GITHUB_APP_TOKEN_FILE", "")
	c.AllowPATAuth, err = envBool(env, "ALLOW_PAT_AUTH", false)
	if err != nil {
		return nil, err
	}

	c.ScaleSetName = env.getString("SCALESET_NAME", "docker-ci")
	c.ScaleSetLabels = splitLabels(env.getString("SCALESET_LABELS", ""))
	c.RunnerGroup = env.getString("RUNNER_GROUP", "Default")
	c.ControllerInst = env.getString("CONTROLLER_INSTANCE_ID", "docker-ci-01")

	c.MinIdleRunners, err = env.getInt("MIN_IDLE_RUNNERS", 0)
	if err != nil {
		return nil, err
	}
	c.MaxRunners, err = env.getInt("MAX_RUNNERS", 2)
	if err != nil {
		return nil, err
	}
	c.MaxConcurrentP, err = env.getInt("MAX_CONCURRENT_PROVISIONING", 2)
	if err != nil {
		return nil, err
	}

	c.ControllerImage = env.getString("CONTROLLER_IMAGE", "")
	c.RunnerImage = env.getString("RUNNER_IMAGE", "")
	c.DindImage = env.getString("DIND_IMAGE", "")

	c.DockerHost = env.getString("DOCKER_HOST", "unix:///run/ci-docker/docker.sock")
	c.RequireRootlessDocker, err = envBool(env, "REQUIRE_ROOTLESS_DOCKER", true)
	if err != nil {
		return nil, err
	}
	c.RequireRunnerImageDigest, err = envBool(env, "REQUIRE_RUNNER_IMAGE_DIGEST", true)
	if err != nil {
		return nil, err
	}
	c.DockerTLSVerify = env.getString("DOCKER_TLS_VERIFY", "")
	c.DockerCertPath = env.getString("DOCKER_CERT_PATH", "")
	if c.DockerCertPath == "" {
		c.DockerCertPath = env.getString("DOCKER_TLS_CERTDIR", "")
	}

	c.RunnerRegistrationTimeout, err = env.getDuration("RUNNER_REGISTRATION_TIMEOUT", 5*time.Minute)
	if err != nil {
		return nil, err
	}
	c.RunnerIdleTimeout, err = env.getDuration("RUNNER_IDLE_TIMEOUT", 10*time.Minute)
	if err != nil {
		return nil, err
	}
	c.RunnerMaxLifetime, err = env.getDuration("RUNNER_MAX_LIFETIME", 6*time.Hour)
	if err != nil {
		return nil, err
	}
	c.ShutdownTimeout, err = env.getDuration("SHUTDOWN_TIMEOUT", 45*time.Second)
	if err != nil {
		return nil, err
	}

	c.DindCPUs = env.getString("DIND_CPUS", "4")
	c.DindMemory = env.getString("DIND_MEMORY", "8g")
	c.DindPIDs = env.getString("DIND_PIDS", "2048")
	c.ControllerCPUs = env.getString("CONTROLLER_CPUS", "1")
	c.ControllerMemory = env.getString("CONTROLLER_MEMORY", "512m")
	c.ControllerPIDs = env.getString("CONTROLLER_PIDS", "128")

	mode := ResourceLimitMode(env.getString("RUNNER_RESOURCE_LIMIT_MODE", string(LimitModeAggregate)))
	c.RunnerResourceLimitMode = mode
	c.RunnerMemoryMiB, err = env.getInt64("RUNNER_MEMORY_MIB", 0)
	if err != nil {
		return nil, err
	}
	c.RunnerNanoCPUs, err = env.getInt64("RUNNER_NANO_CPUS", 0)
	if err != nil {
		return nil, err
	}
	c.RunnerPIDsLimit, err = env.getInt64("RUNNER_PIDS_LIMIT", 0)
	if err != nil {
		return nil, err
	}

	c.LogLevel = env.getString("LOG_LEVEL", "info")
	c.LogFormat = env.getString("LOG_FORMAT", "json")
	c.MetricsAddr = env.getString("METRICS_ADDR", "")
	c.HealthAddr = env.getString("HEALTH_ADDR", "127.0.0.1:8080")
	c.StateDir = env.getString("STATE_DIR", "")

	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

func fromProcess() Env {
	env := make(Env, len(os.Environ()))
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

func envBool(env Env, key string, def bool) (bool, error) {
	v := strings.TrimSpace(env.get(key))
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s: invalid boolean %q", key, v)
	}
	return b, nil
}

func splitLabels(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// Validate checks the configuration and returns an actionable error. It
// fails closed: ambiguous or unsafe configurations are rejected.
func (c *Config) Validate() error {
	var errs []string
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Sprintf(format, args...))
	}

	if c.GitHubURL == "" {
		fail("GITHUB_URL is required, e.g. https://github.com/org/repo")
	} else if err := validateGitHubURL(c.GitHubURL); err != nil {
		fail("GITHUB_URL: %v", err)
	}

	if c.GitHubAppClientID == "" && c.PersonalAccessToken == "" {
		fail("authentication requires GitHub App credentials (GITHUB_APP_CLIENT_ID, GITHUB_APP_INSTALLATION_ID, GITHUB_APP_PRIVATE_KEY_FILE) or, only when ALLOW_PAT_AUTH=true, GITHUB_APP_TOKEN_FILE")
	}
	if c.GitHubAppClientID != "" {
		if c.GitHubAppInstallID <= 0 {
			fail("GITHUB_APP_INSTALLATION_ID is required and must be a positive integer when using GitHub App authentication")
		}
		if c.GitHubAppPrivateKey == "" {
			fail("GITHUB_APP_PRIVATE_KEY_FILE is required (path to a mounted PEM private key file)")
		} else if err := validatePrivateKeyFile(c.GitHubAppPrivateKey); err != nil {
			fail("GITHUB_APP_PRIVATE_KEY_FILE: %v", err)
		}
	}
	if c.PersonalAccessToken != "" {
		if !c.AllowPATAuth {
			fail("personal access token authentication is disabled; set ALLOW_PAT_AUTH=true to opt in (not recommended)")
		}
		if _, err := os.Stat(c.PersonalAccessToken); err != nil {
			fail("GITHUB_APP_TOKEN_FILE: %v", err)
		}
	}

	if c.ScaleSetName == "" {
		fail("SCALESET_NAME is required")
	}
	for i, label := range c.ScaleSetLabels {
		if strings.TrimSpace(label) == "" {
			fail("SCALESET_LABELS: label at index %d is empty", i)
		}
	}
	if c.RunnerGroup == "" {
		fail("RUNNER_GROUP is required")
	}
	if c.ControllerInst == "" {
		fail("CONTROLLER_INSTANCE_ID is required")
	}

	if c.MinIdleRunners < 0 {
		fail("MIN_IDLE_RUNNERS must be >= 0")
	}
	if c.MaxRunners <= 0 {
		fail("MAX_RUNNERS must be > 0")
	}
	if c.MaxRunners < c.MinIdleRunners {
		fail("MAX_RUNNERS must be >= MIN_IDLE_RUNNERS")
	}
	if c.MaxConcurrentP <= 0 {
		fail("MAX_CONCURRENT_PROVISIONING must be > 0")
	}
	if c.MaxConcurrentP > c.MaxRunners {
		fail("MAX_CONCURRENT_PROVISIONING must be <= MAX_RUNNERS")
	}

	if c.RunnerImage == "" {
		fail("RUNNER_IMAGE is required, e.g. ghcr.io/actions/actions-runner@sha256:...")
	} else if c.RequireRunnerImageDigest && !hasDigest(c.RunnerImage) {
		fail("RUNNER_IMAGE must be an immutable digest reference (repo@sha256:<64 hex>) when REQUIRE_RUNNER_IMAGE_DIGEST=true")
	}

	if c.DockerHost == "" {
		fail("DOCKER_HOST is required")
	} else if err := validateDockerHost(c.DockerHost, c.DockerTLSVerify, c.DockerCertPath); err != nil {
		fail("DOCKER_HOST: %v", err)
	}

	if c.RunnerRegistrationTimeout <= 0 {
		fail("RUNNER_REGISTRATION_TIMEOUT must be > 0")
	}
	if c.RunnerIdleTimeout <= 0 {
		fail("RUNNER_IDLE_TIMEOUT must be > 0")
	}
	if c.RunnerMaxLifetime <= 0 {
		fail("RUNNER_MAX_LIFETIME must be > 0")
	}
	if c.ShutdownTimeout <= 0 {
		fail("SHUTDOWN_TIMEOUT must be > 0")
	}

	switch c.RunnerResourceLimitMode {
	case LimitModeAggregate, LimitModeStrict:
	default:
		fail("RUNNER_RESOURCE_LIMIT_MODE must be %q or %q", LimitModeAggregate, LimitModeStrict)
	}
	if c.RunnerResourceLimitMode == LimitModeStrict {
		if c.RunnerMemoryMiB <= 0 || c.RunnerNanoCPUs <= 0 || c.RunnerPIDsLimit <= 0 {
			fail("RUNNER_RESOURCE_LIMIT_MODE=strict requires positive RUNNER_MEMORY_MIB, RUNNER_NANO_CPUS and RUNNER_PIDS_LIMIT")
		}
	}
	if c.RunnerMemoryMiB < 0 || c.RunnerNanoCPUs < 0 || c.RunnerPIDsLimit < 0 {
		fail("runner resource limits must not be negative")
	}

	switch strings.ToLower(c.LogFormat) {
	case "json", "text":
	default:
		fail("LOG_FORMAT must be json or text")
	}
	switch strings.ToLower(c.LogLevel) {
	case "debug", "info", "warn", "error":
	default:
		fail("LOG_LEVEL must be debug, info, warn or error")
	}

	if len(errs) > 0 {
		return fmt.Errorf("invalid configuration:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

func validateGitHubURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("not a valid URL: %w", err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("scheme must be https, got %q", u.Scheme)
	}
	if u.User != nil {
		return fmt.Errorf("must not contain user info")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("must not contain a query or fragment")
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	switch len(parts) {
	case 1, 2, 3: // org, org/repo, enterprises/name/org(/repo)
		if parts[0] == "" {
			return fmt.Errorf("path is empty")
		}
	default:
		return fmt.Errorf("path must point to an enterprise, organisation or repository")
	}
	return nil
}

func validatePrivateKeyFile(p string) error {
	if !strings.HasSuffix(path.Clean(p), ".pem") && !strings.Contains(p, ".pem") {
		// Not fatal: some deployments use different names; we only check readability and PEM encoding.
		_ = p
	}
	// #nosec G304 -- the path is an operator-provided configuration value
	// (GITHUB_APP_PRIVATE_KEY_FILE), not user input; reading it is the
	// feature. Validation rejects unreadable or malformed keys.
	data, err := os.ReadFile(p)
	if err != nil {
		return fmt.Errorf("cannot read private key file: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return fmt.Errorf("file does not contain a PEM block")
	}
	if _, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		return nil
	}
	if _, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return nil
	}
	if _, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
		return nil
	}
	return fmt.Errorf("PEM block is not a parseable private key")
}

func hasDigest(image string) bool {
	_, ref, ok := strings.Cut(image, "@")
	if !ok || len(ref) != 71 || !strings.HasPrefix(ref, "sha256:") {
		return false
	}
	for _, r := range ref[7:] {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func validateDockerHost(host, tlsVerify, certPath string) error {
	isRemote := strings.HasPrefix(host, "tcp://") || strings.HasPrefix(host, "tcp4://") ||
		strings.HasPrefix(host, "tcp6://") || strings.HasPrefix(host, "tls://")
	if isRemote {
		// Remote endpoints must use mutual TLS with verification. Plaintext
		// TCP is never accepted.
		if !strings.EqualFold(tlsVerify, "1") && !strings.EqualFold(tlsVerify, "true") {
			return fmt.Errorf("remote endpoints require DOCKER_TLS_VERIFY=1 (mutual TLS with certificate verification); plaintext TCP is rejected")
		}
		if certPath == "" {
			return fmt.Errorf("remote endpoints require DOCKER_CERT_PATH (or DOCKER_TLS_CERTDIR) pointing at a directory with ca.pem, cert.pem and key.pem")
		}
		// #nosec G304 -- operator-provided configuration path; the filenames
		// are fixed. Presence is checked, contents are read by the client.
		for _, f := range []string{"ca.pem", "cert.pem", "key.pem"} {
			if _, err := os.Stat(filepath.Join(certPath, f)); err != nil {
				return fmt.Errorf("TLS certificate file %s is missing or unreadable: %w", filepath.Join(certPath, f), err)
			}
		}
		return nil
	}
	if strings.HasPrefix(host, "unix://") || strings.HasPrefix(host, "unix:") {
		return nil
	}
	if strings.HasPrefix(host, "npipe://") {
		return nil
	}
	if strings.HasPrefix(host, "ssh://") {
		return fmt.Errorf("ssh endpoints are not supported")
	}
	return fmt.Errorf("unsupported scheme in %q; expected unix://, tls:// or verified tcp://", host)
}

// Sanitised returns a copy-safe description of non-secret configuration for
// the validate-config command. Secret material is never included.
func (c *Config) Sanitised() map[string]string {
	return map[string]string{
		"github_url":                  c.GitHubURL,
		"github_app_client_id":        c.GitHubAppClientID,
		"github_app_installation_id":  strconv.FormatInt(c.GitHubAppInstallID, 10),
		"pat_auth_enabled":            strconv.FormatBool(c.AllowPATAuth && c.PersonalAccessToken != ""),
		"scaleset_name":               c.ScaleSetName,
		"scaleset_labels":             strings.Join(c.ScaleSetLabels, ","),
		"runner_group":                c.RunnerGroup,
		"controller_instance_id":      c.ControllerInst,
		"min_idle_runners":            strconv.Itoa(c.MinIdleRunners),
		"max_runners":                 strconv.Itoa(c.MaxRunners),
		"max_concurrent_provisioning": strconv.Itoa(c.MaxConcurrentP),
		"runner_image":                c.RunnerImage,
		"docker_host":                 c.DockerHost,
		"require_rootless_docker":     strconv.FormatBool(c.RequireRootlessDocker),
		"require_runner_image_digest": strconv.FormatBool(c.RequireRunnerImageDigest),
		"runner_resource_limit_mode":  string(c.RunnerResourceLimitMode),
		"runner_registration_timeout": c.RunnerRegistrationTimeout.String(),
		"runner_idle_timeout":         c.RunnerIdleTimeout.String(),
		"runner_max_lifetime":         c.RunnerMaxLifetime.String(),
		"shutdown_timeout":            c.ShutdownTimeout.String(),
		"runner_memory_mib":           strconv.FormatInt(c.RunnerMemoryMiB, 10),
		"runner_nano_cpus":            strconv.FormatInt(c.RunnerNanoCPUs, 10),
		"runner_pids_limit":           strconv.FormatInt(c.RunnerPIDsLimit, 10),
		"log_level":                   c.LogLevel,
		"log_format":                  c.LogFormat,
		"metrics_enabled":             strconv.FormatBool(c.MetricsAddr != ""),
		"health_addr":                 c.HealthAddr,
	}
}
