// Package config implements typed configuration for github-runner-autoscaler
// with validation that fails closed.
//
// Two sources produce the same model:
//
//   - the versioned YAML file selected by CONFIG_FILE (multiple scale sets,
//     named authentication profiles, global capacity), see file.go;
//   - the legacy single-scale-set environment variables (GITHUB_URL,
//     SCALESET_NAME, MAX_RUNNERS, ...), used when CONFIG_FILE is unset and
//     translated into a model with exactly one scale set.
//
// Shared infrastructure settings (Docker endpoint, runner image, resource
// limits, state directory, logging, health) always come from the
// environment. The controller only ever consumes the unified model, so there
// is one autoscaling implementation for both sources.
package config

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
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

// Source identifies where the scale set configuration came from.
type Source string

const (
	// SourceEnvironment is the legacy single-scale-set environment
	// configuration (CONFIG_FILE unset).
	SourceEnvironment Source = "environment"
	// SourceFile is the versioned YAML configuration file (CONFIG_FILE).
	SourceFile Source = "file"
)

// AuthType is the type of a GitHub authentication profile.
type AuthType string

const (
	// AuthGitHubApp authenticates as a GitHub App installation.
	AuthGitHubApp AuthType = "github-app"
	// AuthPersonalAccessToken authenticates with a personal access token.
	// It is only available in legacy environment mode and only with
	// ALLOW_PAT_AUTH=true.
	AuthPersonalAccessToken AuthType = "personal-access-token"
)

// SchedulingRoundRobin is the only supported scheduling policy.
const SchedulingRoundRobin = "round-robin"

// LegacyScaleSetID is the stable local ID of the single scale set configured
// through legacy environment variables, and LegacyAuthProfile the name of its
// authentication profile.
const (
	LegacyScaleSetID  = "default"
	LegacyAuthProfile = "default"
)

// AuthProfile is a named, reusable GitHub authentication profile. It holds
// only references to secret material (file paths), never the secrets.
type AuthProfile struct {
	Name           string
	Type           AuthType
	ClientID       string
	InstallationID int64
	PrivateKeyFile string // GitHub App private key (PEM), mounted read-only
	TokenFile      string // personal access token file (legacy PAT mode)
}

// Global holds limits shared by all scale sets.
type Global struct {
	// MaxRunners is the hard limit on runner containers that exist or may
	// exist across all scale sets.
	MaxRunners int
	// MaxConcurrentProvisioning bounds unresolved provisioning operations
	// across all scale sets.
	MaxConcurrentProvisioning int
	// Scheduling is the capacity scheduling policy (round-robin).
	Scheduling string
	// MaxProbeSlots (global.admission.max_probe_slots) is the global
	// demand-discovery probe budget: the maximum number of jobs admitted
	// (advertised to GitHub) beyond free physical capacity, across all
	// scale sets. 0 admits nothing beyond free capacity (a scale set whose
	// demand is invisible may then wait until capacity is shared with it).
	MaxProbeSlots int
}

// DefaultMaxProbeSlots is the default global probe budget.
const DefaultMaxProbeSlots = 1

// ScaleSet is the effective configuration of one independently managed
// runner scale set, with defaults already applied.
type ScaleSet struct {
	// ID is the stable local identity used for state, ownership labels,
	// logs and metrics. It never changes for the lifetime of the scale set.
	ID string
	// Scope is the normalised GitHub registration scope.
	Scope Scope
	// Name is the remote scale set name (what workflows target in runs-on).
	Name string
	// Labels are the scale set labels; empty means the name only.
	Labels []string
	// RunnerGroup is the runner group name.
	RunnerGroup string
	// Authentication names the profile in Config.Authentication.
	Authentication string

	MinIdleRunners            int
	MaxRunners                int // 0 drains the scale set
	MaxConcurrentProvisioning int

	RegistrationTimeout time.Duration
	IdleTimeout         time.Duration
	MaxLifetime         time.Duration

	// AdoptLegacyRunners marks the scale set that inherits runners created
	// by a single-scale-set (1.x) deployment, whose containers and state
	// records carry no local scale set ID. Implied in legacy environment
	// mode.
	AdoptLegacyRunners bool

	// Origins records, for each inheritable setting, whether its value was
	// set on the scale set, inherited from defaults, or is the built-in
	// default ("scale_set", "defaults", "built-in", or "environment").
	Origins map[string]string
}

// EffectiveLabels returns the configured labels, or the scale set name when
// none are configured (the scale set is then targeted by its name).
func (s ScaleSet) EffectiveLabels() []string {
	if len(s.Labels) > 0 {
		return append([]string(nil), s.Labels...)
	}
	return []string{s.Name}
}

// RemoteIdentity is the remote scale set identity used for duplicate
// detection: two local IDs must never manage the same remote scale set.
func (s ScaleSet) RemoteIdentity() string {
	return s.Scope.Key() + "#" + strings.ToLower(s.Name)
}

// Config is the complete typed configuration.
type Config struct {
	// Source and ConfigFile describe where the scale set configuration came
	// from.
	Source     Source
	ConfigFile string

	// Authentication profiles by name.
	Authentication map[string]AuthProfile
	// Global capacity limits.
	Global Global
	// ScaleSets in configuration order (at least one).
	ScaleSets []ScaleSet

	// AllowPATAuth opts in to personal access token authentication (legacy
	// environment mode only).
	AllowPATAuth bool

	ControllerInst string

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

	ShutdownTimeout time.Duration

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

// ScaleSet returns the scale set with the given local ID.
func (c *Config) ScaleSet(id string) (ScaleSet, bool) {
	for _, s := range c.ScaleSets {
		if s.ID == id {
			return s, true
		}
	}
	return ScaleSet{}, false
}

// SecretFiles returns the paths of every configured secret file (private
// keys and token files). The paths themselves are not secret.
func (c *Config) SecretFiles() []string {
	var out []string
	for _, name := range c.profileNames() {
		p := c.Authentication[name]
		if p.PrivateKeyFile != "" {
			out = append(out, p.PrivateKeyFile)
		}
		if p.TokenFile != "" {
			out = append(out, p.TokenFile)
		}
	}
	return out
}

func (c *Config) profileNames() []string {
	names := make([]string, 0, len(c.Authentication))
	for n := range c.Authentication {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Env overrides used by Load; exposed for tests.
type Env map[string]string

func (e Env) get(key string) string { return e[key] }

// isSet reports whether key holds a non-blank value.
func (e Env) isSet(key string) bool { return strings.TrimSpace(e.get(key)) != "" }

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

// Built-in defaults shared by both configuration sources.
const (
	defaultRunnerGroup         = "Default"
	defaultMinIdleRunners      = 0
	defaultConcurrentProvision = 2
	defaultRegistrationTimeout = 5 * time.Minute
	defaultIdleTimeout         = 10 * time.Minute
	defaultMaxLifetime         = 6 * time.Hour
)

// Load reads configuration from env (defaults to the process environment),
// applies defaults and validates. When CONFIG_FILE is set the scale set
// configuration is read from that file; otherwise the legacy environment
// variables are used. It never contacts GitHub or Docker.
func Load(env Env) (*Config, error) {
	if env == nil {
		env = fromProcess()
	}
	c := &Config{}
	if err := c.loadInfrastructure(env); err != nil {
		return nil, err
	}
	if path := env.getString("CONFIG_FILE", ""); path != "" {
		c.Source = SourceFile
		c.ConfigFile = path
		if err := c.loadFile(path, env); err != nil {
			return nil, err
		}
	} else {
		c.Source = SourceEnvironment
		if err := c.loadLegacy(env); err != nil {
			return nil, err
		}
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// loadInfrastructure reads the shared infrastructure settings, which come
// from the environment in both modes.
func (c *Config) loadInfrastructure(env Env) error {
	var err error
	c.AllowPATAuth, err = envBool(env, "ALLOW_PAT_AUTH", false)
	if err != nil {
		return err
	}
	c.ControllerInst = env.getString("CONTROLLER_INSTANCE_ID", "docker-ci-01")

	c.ControllerImage = env.getString("CONTROLLER_IMAGE", "")
	c.RunnerImage = env.getString("RUNNER_IMAGE", "")
	c.DindImage = env.getString("DIND_IMAGE", "")

	c.DockerHost = env.getString("DOCKER_HOST", "unix:///run/ci-docker/docker.sock")
	c.RequireRootlessDocker, err = envBool(env, "REQUIRE_ROOTLESS_DOCKER", true)
	if err != nil {
		return err
	}
	c.RequireRunnerImageDigest, err = envBool(env, "REQUIRE_RUNNER_IMAGE_DIGEST", true)
	if err != nil {
		return err
	}
	c.DockerTLSVerify = env.getString("DOCKER_TLS_VERIFY", "")
	c.DockerCertPath = env.getString("DOCKER_CERT_PATH", "")
	if c.DockerCertPath == "" {
		c.DockerCertPath = env.getString("DOCKER_TLS_CERTDIR", "")
	}

	c.ShutdownTimeout, err = env.getDuration("SHUTDOWN_TIMEOUT", 45*time.Second)
	if err != nil {
		return err
	}

	c.DindCPUs = env.getString("DIND_CPUS", "4")
	c.DindMemory = env.getString("DIND_MEMORY", "8g")
	c.DindPIDs = env.getString("DIND_PIDS", "2048")
	c.ControllerCPUs = env.getString("CONTROLLER_CPUS", "1")
	c.ControllerMemory = env.getString("CONTROLLER_MEMORY", "512m")
	c.ControllerPIDs = env.getString("CONTROLLER_PIDS", "128")

	c.RunnerResourceLimitMode = ResourceLimitMode(env.getString("RUNNER_RESOURCE_LIMIT_MODE", string(LimitModeAggregate)))
	if c.RunnerMemoryMiB, err = env.getInt64("RUNNER_MEMORY_MIB", 0); err != nil {
		return err
	}
	if c.RunnerNanoCPUs, err = env.getInt64("RUNNER_NANO_CPUS", 0); err != nil {
		return err
	}
	if c.RunnerPIDsLimit, err = env.getInt64("RUNNER_PIDS_LIMIT", 0); err != nil {
		return err
	}

	c.LogLevel = env.getString("LOG_LEVEL", "info")
	c.LogFormat = env.getString("LOG_FORMAT", "json")
	c.MetricsAddr = env.getString("METRICS_ADDR", "")
	c.HealthAddr = env.getString("HEALTH_ADDR", "127.0.0.1:8080")
	c.StateDir = env.getString("STATE_DIR", "")
	return nil
}

// LegacyScaleSetVariables are the environment variables of the legacy
// single-scale-set configuration. With CONFIG_FILE set they are rejected
// rather than silently ignored or merged.
var LegacyScaleSetVariables = []string{
	"GITHUB_URL",
	"GITHUB_APP_CLIENT_ID",
	"GITHUB_APP_INSTALLATION_ID",
	"GITHUB_APP_PRIVATE_KEY_FILE",
	"GITHUB_APP_TOKEN_FILE",
	"SCALESET_NAME",
	"SCALESET_LABELS",
	"RUNNER_GROUP",
	"MIN_IDLE_RUNNERS",
	"MAX_RUNNERS",
	"MAX_CONCURRENT_PROVISIONING",
	"RUNNER_REGISTRATION_TIMEOUT",
	"RUNNER_IDLE_TIMEOUT",
	"RUNNER_MAX_LIFETIME",
}

// loadLegacy reads the single-scale-set environment configuration and
// translates it into the unified model: one scale set with the stable local
// ID "default", one authentication profile, and global limits equal to the
// scale set limits. Validation reports the environment variable names.
func (c *Config) loadLegacy(env Env) error {
	var errs []string
	fail := func(format string, args ...any) { errs = append(errs, fmt.Sprintf(format, args...)) }

	rawURL := env.getString("GITHUB_URL", "")
	clientID := env.getString("GITHUB_APP_CLIENT_ID", "")
	installID, err := env.getInt64("GITHUB_APP_INSTALLATION_ID", 0)
	if err != nil {
		return err
	}
	keyFile := env.getString("GITHUB_APP_PRIVATE_KEY_FILE", "")
	tokenFile := env.getString("GITHUB_APP_TOKEN_FILE", "")

	name := env.getString("SCALESET_NAME", "docker-ci")
	labels := splitLabels(env.getString("SCALESET_LABELS", ""))
	group := env.getString("RUNNER_GROUP", defaultRunnerGroup)

	minIdle, err := env.getInt("MIN_IDLE_RUNNERS", defaultMinIdleRunners)
	if err != nil {
		return err
	}
	maxRunners, err := env.getInt("MAX_RUNNERS", 2)
	if err != nil {
		return err
	}
	maxConc, err := env.getInt("MAX_CONCURRENT_PROVISIONING", defaultConcurrentProvision)
	if err != nil {
		return err
	}
	regTimeout, err := env.getDuration("RUNNER_REGISTRATION_TIMEOUT", defaultRegistrationTimeout)
	if err != nil {
		return err
	}
	idleTimeout, err := env.getDuration("RUNNER_IDLE_TIMEOUT", defaultIdleTimeout)
	if err != nil {
		return err
	}
	maxLifetime, err := env.getDuration("RUNNER_MAX_LIFETIME", defaultMaxLifetime)
	if err != nil {
		return err
	}

	var scope Scope
	if rawURL == "" {
		fail("GITHUB_URL is required, e.g. https://github.com/org/repo")
	} else if scope, err = ParseScope(rawURL); err != nil {
		fail("GITHUB_URL: %v", err)
	}

	profile := AuthProfile{Name: LegacyAuthProfile}
	switch {
	case clientID == "" && tokenFile == "":
		fail("authentication requires GitHub App credentials (GITHUB_APP_CLIENT_ID, GITHUB_APP_INSTALLATION_ID, GITHUB_APP_PRIVATE_KEY_FILE) or, only when ALLOW_PAT_AUTH=true, GITHUB_APP_TOKEN_FILE")
	case clientID != "":
		profile.Type = AuthGitHubApp
		profile.ClientID = clientID
		profile.InstallationID = installID
		profile.PrivateKeyFile = keyFile
		if installID <= 0 {
			fail("GITHUB_APP_INSTALLATION_ID is required and must be a positive integer when using GitHub App authentication")
		}
		if keyFile == "" {
			fail("GITHUB_APP_PRIVATE_KEY_FILE is required (path to a mounted PEM private key file)")
		} else if err := validatePrivateKeyFile(keyFile); err != nil {
			fail("GITHUB_APP_PRIVATE_KEY_FILE: %v", err)
		}
	default:
		profile.Type = AuthPersonalAccessToken
		profile.TokenFile = tokenFile
	}
	if tokenFile != "" {
		if !c.AllowPATAuth {
			fail("personal access token authentication is disabled; set ALLOW_PAT_AUTH=true to opt in (not recommended)")
		}
		if _, err := os.Stat(tokenFile); err != nil {
			fail("GITHUB_APP_TOKEN_FILE: %v", err)
		}
	}

	for i, label := range labels {
		if strings.TrimSpace(label) == "" {
			fail("SCALESET_LABELS: label at index %d is empty", i)
		}
	}
	if minIdle < 0 {
		fail("MIN_IDLE_RUNNERS must be >= 0")
	}
	if maxRunners <= 0 {
		fail("MAX_RUNNERS must be > 0")
	}
	if maxRunners < minIdle {
		fail("MAX_RUNNERS must be >= MIN_IDLE_RUNNERS")
	}
	if maxConc <= 0 {
		fail("MAX_CONCURRENT_PROVISIONING must be > 0")
	}
	if maxConc > maxRunners {
		fail("MAX_CONCURRENT_PROVISIONING must be <= MAX_RUNNERS")
	}
	if regTimeout <= 0 {
		fail("RUNNER_REGISTRATION_TIMEOUT must be > 0")
	}
	if idleTimeout <= 0 {
		fail("RUNNER_IDLE_TIMEOUT must be > 0")
	}
	if maxLifetime <= 0 {
		fail("RUNNER_MAX_LIFETIME must be > 0")
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid configuration:\n  - %s", strings.Join(errs, "\n  - "))
	}

	origins := map[string]string{}
	for _, k := range inheritableKeys {
		origins[k] = string(SourceEnvironment)
	}
	c.Authentication = map[string]AuthProfile{LegacyAuthProfile: profile}
	c.Global = Global{
		MaxRunners:                maxRunners,
		MaxConcurrentProvisioning: maxConc,
		Scheduling:                SchedulingRoundRobin,
		MaxProbeSlots:             DefaultMaxProbeSlots,
	}
	c.ScaleSets = []ScaleSet{{
		ID:                        LegacyScaleSetID,
		Scope:                     scope,
		Name:                      name,
		Labels:                    labels,
		RunnerGroup:               group,
		Authentication:            LegacyAuthProfile,
		MinIdleRunners:            minIdle,
		MaxRunners:                maxRunners,
		MaxConcurrentProvisioning: maxConc,
		RegistrationTimeout:       regTimeout,
		IdleTimeout:               idleTimeout,
		MaxLifetime:               maxLifetime,
		AdoptLegacyRunners:        true,
		Origins:                   origins,
	}}
	return nil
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

// scaleSetIDPattern restricts local scale set IDs to values that are safe as
// Docker label values, Prometheus label values, state keys and log fields:
// lower-case letters, digits and inner hyphens, at most 40 characters.
var scaleSetIDPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// ValidScaleSetID reports whether id is a valid local scale set ID.
func ValidScaleSetID(id string) bool { return scaleSetIDPattern.MatchString(id) }

// Validate checks the complete configuration and returns an actionable
// error. It fails closed: ambiguous or unsafe configurations are rejected.
// It validates the shared infrastructure settings and the invariants of the
// unified model; source-specific checks (unknown YAML fields, legacy
// variable names) run while loading.
func (c *Config) Validate() error {
	var errs []string
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Sprintf(format, args...))
	}

	if c.ControllerInst == "" {
		fail("CONTROLLER_INSTANCE_ID is required")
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

	errs = append(errs, c.validateModel()...)

	if len(errs) > 0 {
		return fmt.Errorf("invalid configuration:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

// validateModel checks the invariants every configuration source must
// satisfy: scale set identities, authentication references and capacity.
func (c *Config) validateModel() []string {
	var errs []string
	fail := func(format string, args ...any) { errs = append(errs, fmt.Sprintf(format, args...)) }

	if len(c.ScaleSets) == 0 {
		fail("at least one scale set must be configured")
		return errs
	}
	if c.Global.MaxRunners <= 0 {
		fail("global.max_runners must be > 0")
	}
	if c.Global.MaxConcurrentProvisioning <= 0 {
		fail("global.max_concurrent_provisioning must be > 0")
	}
	if c.Global.Scheduling != SchedulingRoundRobin {
		fail("global.scheduling must be %q, got %q", SchedulingRoundRobin, c.Global.Scheduling)
	}
	if c.Global.MaxProbeSlots < 0 {
		fail("global.admission.max_probe_slots must be >= 0")
	} else if c.Global.MaxProbeSlots > c.Global.MaxRunners && c.Global.MaxRunners > 0 {
		fail("global.admission.max_probe_slots (%d) must not exceed global.max_runners (%d)", c.Global.MaxProbeSlots, c.Global.MaxRunners)
	}

	ids := map[string]bool{}
	remotes := map[string]string{}
	hostsByProfile := map[string]map[string]bool{}
	adopters := 0
	minIdleTotal := 0
	for _, s := range c.ScaleSets {
		where := fmt.Sprintf("scale set %q", s.ID)
		if !ValidScaleSetID(s.ID) {
			fail("%s: id must be 1-40 lower-case letters, digits or inner hyphens (it is used in Docker labels, metrics and state)", where)
		}
		if ids[s.ID] {
			fail("duplicate scale set id %q", s.ID)
		}
		ids[s.ID] = true
		if s.Scope.URL == "" {
			fail("%s: github_url is required", where)
		}
		if strings.TrimSpace(s.Name) == "" {
			fail("%s: name is required", where)
		}
		if s.Scope.URL != "" && s.Name != "" {
			if other, dup := remotes[s.RemoteIdentity()]; dup {
				fail("scale sets %q and %q both manage the remote scale set %q at %s; each remote scale set must have exactly one local id",
					other, s.ID, s.Name, s.Scope.URL)
			} else {
				remotes[s.RemoteIdentity()] = s.ID
			}
		}
		seen := map[string]bool{}
		for i, l := range s.Labels {
			if strings.TrimSpace(l) == "" {
				fail("%s: label at index %d is empty", where, i)
			}
			if seen[l] {
				fail("%s: duplicate label %q", where, l)
			}
			seen[l] = true
		}
		if strings.TrimSpace(s.RunnerGroup) == "" {
			fail("%s: runner_group is required", where)
		}
		if s.MinIdleRunners < 0 {
			fail("%s: min_idle_runners must be >= 0", where)
		}
		if s.MaxRunners < 0 {
			fail("%s: max_runners must be >= 0 (0 drains the scale set)", where)
		}
		if s.MinIdleRunners > s.MaxRunners {
			fail("%s: min_idle_runners (%d) must not exceed max_runners (%d)", where, s.MinIdleRunners, s.MaxRunners)
		}
		if s.MaxConcurrentProvisioning <= 0 {
			fail("%s: max_concurrent_provisioning must be > 0", where)
		}
		if s.RegistrationTimeout <= 0 {
			fail("%s: registration_timeout must be > 0", where)
		}
		if s.IdleTimeout <= 0 {
			fail("%s: idle_timeout must be > 0", where)
		}
		if s.MaxLifetime <= 0 {
			fail("%s: max_lifetime must be > 0", where)
		}
		minIdleTotal += s.MinIdleRunners
		if s.AdoptLegacyRunners {
			adopters++
		}

		p, ok := c.Authentication[s.Authentication]
		switch {
		case s.Authentication == "":
			fail("%s: no authentication profile (set authentication on the scale set or in defaults)", where)
		case !ok:
			fail("%s: authentication profile %q is not defined", where, s.Authentication)
		case s.Scope.Host != "":
			if hostsByProfile[p.Name] == nil {
				hostsByProfile[p.Name] = map[string]bool{}
			}
			hostsByProfile[p.Name][s.Scope.Host] = true
		}
	}
	if minIdleTotal > c.Global.MaxRunners && c.Global.MaxRunners > 0 {
		fail("the sum of min_idle_runners across scale sets (%d) exceeds global.max_runners (%d)", minIdleTotal, c.Global.MaxRunners)
	}
	if adopters > 1 {
		fail("adopt_legacy_runners may be set on at most one scale set")
	}

	for _, name := range c.profileNames() {
		p := c.Authentication[name]
		where := fmt.Sprintf("authentication profile %q", name)
		switch p.Type {
		case AuthGitHubApp:
			if strings.TrimSpace(p.ClientID) == "" {
				fail("%s: client_id is required", where)
			}
			if p.InstallationID <= 0 {
				fail("%s: installation_id must be a positive integer", where)
			}
			if p.PrivateKeyFile == "" {
				fail("%s: private_key_file is required", where)
			} else if err := validatePrivateKeyFile(p.PrivateKeyFile); err != nil {
				fail("%s: private_key_file: %v", where, err)
			}
		case AuthPersonalAccessToken:
			if c.Source != SourceEnvironment {
				fail("%s: personal access token authentication is only supported in legacy environment mode", where)
			}
			if !c.AllowPATAuth {
				fail("%s: personal access token authentication requires ALLOW_PAT_AUTH=true", where)
			}
		default:
			fail("%s: unsupported type %q (supported: %q)", where, p.Type, AuthGitHubApp)
		}
		// An App identity belongs to one GitHub host; using it against
		// another host would send its signed JWT to an unrelated service.
		if hosts := hostsByProfile[name]; len(hosts) > 1 {
			list := make([]string, 0, len(hosts))
			for h := range hosts {
				list = append(list, h)
			}
			sort.Strings(list)
			fail("%s is used for different GitHub hosts (%s); define one profile per host", where, strings.Join(list, ", "))
		}
	}
	return errs
}

func validatePrivateKeyFile(p string) error {
	// #nosec G304 -- the path is an operator-provided configuration value
	// (a private key file), not user input; reading it is the feature.
	// Validation rejects unreadable or malformed keys.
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
