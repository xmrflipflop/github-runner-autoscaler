package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"
)

// SupportedVersion is the only supported configuration file schema version.
const SupportedVersion = 1

// maxConfigFileSize bounds the configuration file read into memory.
const maxConfigFileSize = 1 << 20

// Origins of an effective scale set setting (see ScaleSet.Origins).
const (
	OriginScaleSet = "scale_set"
	OriginDefaults = "defaults"
	OriginBuiltIn  = "built-in"
)

// Setting keys shared by the file schema, origins and sanitised output.
const (
	keyAuthentication            = "authentication"
	keyRunnerGroup               = "runner_group"
	keyMinIdleRunners            = "min_idle_runners"
	keyMaxRunners                = "max_runners"
	keyMaxConcurrentProvisioning = "max_concurrent_provisioning"
	keyRegistrationTimeout       = "registration_timeout"
	keyIdleTimeout               = "idle_timeout"
	keyMaxLifetime               = "max_lifetime"
)

// inheritableKeys are the scale set settings that may be inherited from the
// defaults section.
var inheritableKeys = []string{
	keyAuthentication,
	keyRunnerGroup,
	keyMinIdleRunners,
	keyMaxRunners,
	keyMaxConcurrentProvisioning,
	keyRegistrationTimeout,
	keyIdleTimeout,
	keyMaxLifetime,
}

// The file schema. Every optional value is a pointer so an omitted value
// (nil, inherited) is distinguishable from an explicit zero.

type fileConfig struct {
	Version        *int                 `yaml:"version"`
	Global         *fileGlobal          `yaml:"global"`
	Defaults       *fileDefaults        `yaml:"defaults"`
	Authentication map[string]*fileAuth `yaml:"authentication"`
	ScaleSets      []*fileScaleSet      `yaml:"scale_sets"`
}

type fileGlobal struct {
	MaxRunners                *int           `yaml:"max_runners"`
	MaxConcurrentProvisioning *int           `yaml:"max_concurrent_provisioning"`
	Scheduling                *string        `yaml:"scheduling"`
	Admission                 *fileAdmission `yaml:"admission"`
}

type fileAdmission struct {
	MaxProbeSlots *int `yaml:"max_probe_slots"`
}

type fileDefaults struct {
	Authentication            *string   `yaml:"authentication"`
	RunnerGroup               *string   `yaml:"runner_group"`
	MinIdleRunners            *int      `yaml:"min_idle_runners"`
	MaxRunners                *int      `yaml:"max_runners"`
	MaxConcurrentProvisioning *int      `yaml:"max_concurrent_provisioning"`
	RegistrationTimeout       *duration `yaml:"registration_timeout"`
	IdleTimeout               *duration `yaml:"idle_timeout"`
	MaxLifetime               *duration `yaml:"max_lifetime"`
}

type fileAuth struct {
	Type           string `yaml:"type"`
	ClientID       string `yaml:"client_id"`
	InstallationID int64  `yaml:"installation_id"`
	PrivateKeyFile string `yaml:"private_key_file"`
}

type fileScaleSet struct {
	ID                 string   `yaml:"id"`
	GitHubURL          string   `yaml:"github_url"`
	Name               string   `yaml:"name"`
	Labels             []string `yaml:"labels"`
	AdoptLegacyRunners *bool    `yaml:"adopt_legacy_runners"`
	fileDefaults       `yaml:",inline"`
}

// duration is a YAML duration written as a Go duration string ("5m", "6h").
// Bare numbers are rejected: their unit would be ambiguous.
type duration struct{ d time.Duration }

// The decoder prefixes the error with the line number.
func (d *duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode || n.Tag != "!!str" {
		return fmt.Errorf("duration must be a string such as \"5m\" or \"6h\"")
	}
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("invalid duration %q", n.Value)
	}
	d.d = v
	return nil
}

// decodeFile strictly decodes a configuration document: unknown fields,
// duplicate keys, multiple documents and type mismatches are errors. The
// strict options are explicit rather than relying on yaml v4 defaults.
func decodeFile(data []byte) (*fileConfig, error) {
	dec, err := yaml.NewLoader(bytes.NewReader(data), yaml.WithKnownFields(), yaml.WithUniqueKeys())
	if err != nil {
		return nil, err
	}
	var fc fileConfig
	if err := dec.Load(&fc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("configuration file is empty")
		}
		return nil, err
	}
	var extra yaml.Node
	if err := dec.Load(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("configuration file must contain exactly one YAML document")
	}
	return &fc, nil
}

// loadFile reads the YAML configuration file and builds the unified model.
// Legacy scale set variables in the environment are rejected rather than
// merged: the file is the single source of scale set configuration.
func (c *Config) loadFile(path string, env Env) error {
	var conflicts []string
	for _, k := range LegacyScaleSetVariables {
		if env.isSet(k) {
			conflicts = append(conflicts, k)
		}
	}
	if len(conflicts) > 0 {
		return fmt.Errorf("invalid configuration:\n  - CONFIG_FILE is set, but legacy scale set variables are also set (%s); "+
			"with a configuration file, scale sets, authentication and capacity are configured only in the file. Remove these variables",
			strings.Join(conflicts, ", "))
	}
	if c.AllowPATAuth {
		return fmt.Errorf("invalid configuration:\n  - ALLOW_PAT_AUTH=true is not supported with CONFIG_FILE; configuration files support GitHub App authentication only")
	}

	// #nosec G304 -- CONFIG_FILE is operator-provided configuration; reading
	// it is the feature.
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("CONFIG_FILE: cannot read configuration file: %w", err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxConfigFileSize+1))
	if err != nil {
		return fmt.Errorf("CONFIG_FILE: cannot read configuration file: %w", err)
	}
	if len(data) > maxConfigFileSize {
		return fmt.Errorf("CONFIG_FILE: configuration file exceeds %d bytes", maxConfigFileSize)
	}
	fc, err := decodeFile(data)
	if err != nil {
		return fmt.Errorf("CONFIG_FILE %s: %w", path, err)
	}
	return c.applyFile(fc)
}

// applyFile validates the decoded document and translates it into the
// unified model, applying inheritance: scale set value, then defaults, then
// the built-in default.
func (c *Config) applyFile(fc *fileConfig) error {
	var errs []string
	fail := func(format string, args ...any) { errs = append(errs, fmt.Sprintf(format, args...)) }

	switch {
	case fc.Version == nil:
		fail("version is required (supported: %d)", SupportedVersion)
	case *fc.Version != SupportedVersion:
		fail("unsupported configuration version %d (supported: %d)", *fc.Version, SupportedVersion)
	}

	g := fc.Global
	if g == nil {
		g = &fileGlobal{}
	}
	c.Global = Global{MaxConcurrentProvisioning: defaultConcurrentProvision, Scheduling: SchedulingRoundRobin, MaxProbeSlots: DefaultMaxProbeSlots}
	if g.MaxRunners == nil {
		fail("global.max_runners is required (the hard limit on runners across all scale sets)")
	} else {
		c.Global.MaxRunners = *g.MaxRunners
	}
	if g.MaxConcurrentProvisioning != nil {
		c.Global.MaxConcurrentProvisioning = *g.MaxConcurrentProvisioning
	}
	if g.Scheduling != nil {
		c.Global.Scheduling = *g.Scheduling
	}
	if g.Admission != nil && g.Admission.MaxProbeSlots != nil {
		c.Global.MaxProbeSlots = *g.Admission.MaxProbeSlots
	}

	c.Authentication = map[string]AuthProfile{}
	for name, a := range fc.Authentication {
		if a == nil {
			fail("authentication profile %q is empty", name)
			continue
		}
		if !validProfileName(name) {
			fail("authentication profile name %q must be 1-64 letters, digits, '.', '_' or '-'", name)
		}
		c.Authentication[name] = AuthProfile{
			Name:           name,
			Type:           AuthType(a.Type),
			ClientID:       a.ClientID,
			InstallationID: a.InstallationID,
			PrivateKeyFile: a.PrivateKeyFile,
		}
	}

	d := fc.Defaults
	if d == nil {
		d = &fileDefaults{}
	}
	if len(fc.ScaleSets) == 0 {
		fail("scale_sets must list at least one scale set")
	}
	for i, fs := range fc.ScaleSets {
		if fs == nil {
			fail("scale_sets[%d] is empty", i)
			continue
		}
		s, problems := buildScaleSet(i, fs, d, c.Global.MaxRunners)
		errs = append(errs, problems...)
		c.ScaleSets = append(c.ScaleSets, s)
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid configuration:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

func buildScaleSet(i int, fs *fileScaleSet, d *fileDefaults, globalMax int) (ScaleSet, []string) {
	var errs []string
	where := fmt.Sprintf("scale_sets[%d]", i)
	if fs.ID != "" {
		where = fmt.Sprintf("scale set %q", fs.ID)
	}
	s := ScaleSet{
		ID:      fs.ID,
		Name:    fs.Name,
		Labels:  fs.Labels,
		Origins: map[string]string{},
	}
	if fs.ID == "" {
		errs = append(errs, fmt.Sprintf("%s: id is required", where))
	}
	if fs.GitHubURL == "" {
		errs = append(errs, fmt.Sprintf("%s: github_url is required", where))
	} else if scope, err := ParseScope(fs.GitHubURL); err != nil {
		errs = append(errs, fmt.Sprintf("%s: github_url: %v", where, err))
	} else {
		s.Scope = scope
	}
	if fs.AdoptLegacyRunners != nil {
		s.AdoptLegacyRunners = *fs.AdoptLegacyRunners
	}

	s.Authentication = pickString(s.Origins, keyAuthentication, fs.Authentication, d.Authentication, "")
	s.RunnerGroup = pickString(s.Origins, keyRunnerGroup, fs.RunnerGroup, d.RunnerGroup, defaultRunnerGroup)
	s.MinIdleRunners = pickInt(s.Origins, keyMinIdleRunners, fs.MinIdleRunners, d.MinIdleRunners, defaultMinIdleRunners)
	// Without an explicit per-scale-set limit, a scale set may use the
	// whole global capacity.
	s.MaxRunners = pickInt(s.Origins, keyMaxRunners, fs.MaxRunners, d.MaxRunners, globalMax)
	s.MaxConcurrentProvisioning = pickInt(s.Origins, keyMaxConcurrentProvisioning, fs.MaxConcurrentProvisioning, d.MaxConcurrentProvisioning, defaultConcurrentProvision)
	s.RegistrationTimeout = pickDuration(s.Origins, keyRegistrationTimeout, fs.RegistrationTimeout, d.RegistrationTimeout, defaultRegistrationTimeout)
	s.IdleTimeout = pickDuration(s.Origins, keyIdleTimeout, fs.IdleTimeout, d.IdleTimeout, defaultIdleTimeout)
	s.MaxLifetime = pickDuration(s.Origins, keyMaxLifetime, fs.MaxLifetime, d.MaxLifetime, defaultMaxLifetime)
	return s, errs
}

func pickString(origins map[string]string, key string, own, def *string, builtin string) string {
	switch {
	case own != nil:
		origins[key] = OriginScaleSet
		return *own
	case def != nil:
		origins[key] = OriginDefaults
		return *def
	default:
		origins[key] = OriginBuiltIn
		return builtin
	}
}

func pickInt(origins map[string]string, key string, own, def *int, builtin int) int {
	switch {
	case own != nil:
		origins[key] = OriginScaleSet
		return *own
	case def != nil:
		origins[key] = OriginDefaults
		return *def
	default:
		origins[key] = OriginBuiltIn
		return builtin
	}
}

func pickDuration(origins map[string]string, key string, own, def *duration, builtin time.Duration) time.Duration {
	switch {
	case own != nil:
		origins[key] = OriginScaleSet
		return own.d
	case def != nil:
		origins[key] = OriginDefaults
		return def.d
	default:
		origins[key] = OriginBuiltIn
		return builtin
	}
}

func validProfileName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}
