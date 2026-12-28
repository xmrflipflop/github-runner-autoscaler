package config

import "strconv"

// Sanitised returns a description of the effective configuration for the
// validate-config command: the configuration source, shared infrastructure,
// global capacity, authentication profiles and every scale set with its
// inherited values and their origin. Secret material (private key contents,
// tokens, JIT configurations) is never included; only file paths and public
// identifiers are.
func (c *Config) Sanitised() map[string]any {
	infra := map[string]string{
		"controller_instance_id":      c.ControllerInst,
		"runner_image":                c.RunnerImage,
		"docker_host":                 c.DockerHost,
		"require_rootless_docker":     strconv.FormatBool(c.RequireRootlessDocker),
		"require_runner_image_digest": strconv.FormatBool(c.RequireRunnerImageDigest),
		"runner_resource_limit_mode":  string(c.RunnerResourceLimitMode),
		"runner_memory_mib":           strconv.FormatInt(c.RunnerMemoryMiB, 10),
		"runner_nano_cpus":            strconv.FormatInt(c.RunnerNanoCPUs, 10),
		"runner_pids_limit":           strconv.FormatInt(c.RunnerPIDsLimit, 10),
		"shutdown_timeout":            c.ShutdownTimeout.String(),
		"state_dir":                   c.StateDir,
		"log_level":                   c.LogLevel,
		"log_format":                  c.LogFormat,
		"metrics_enabled":             strconv.FormatBool(c.MetricsAddr != ""),
		"health_addr":                 c.HealthAddr,
		"pat_auth_enabled":            strconv.FormatBool(c.AllowPATAuth),
	}

	sumMax, sumMinIdle := 0, 0
	usedBy := map[string][]string{}
	scaleSets := make([]map[string]any, 0, len(c.ScaleSets))
	for _, s := range c.ScaleSets {
		sumMax += s.MaxRunners
		sumMinIdle += s.MinIdleRunners
		usedBy[s.Authentication] = append(usedBy[s.Authentication], s.ID)
		origins := map[string]string{}
		for k, v := range s.Origins {
			origins[k] = v
		}
		scaleSets = append(scaleSets, map[string]any{
			"id":                         s.ID,
			"github_url":                 s.Scope.URL,
			"registration_scope":         s.Scope.Level(),
			"name":                       s.Name,
			"labels":                     s.EffectiveLabels(),
			keyRunnerGroup:               s.RunnerGroup,
			keyAuthentication:            s.Authentication,
			keyMinIdleRunners:            s.MinIdleRunners,
			keyMaxRunners:                s.MaxRunners,
			"draining":                   s.MaxRunners == 0,
			keyMaxConcurrentProvisioning: s.MaxConcurrentProvisioning,
			keyRegistrationTimeout:       s.RegistrationTimeout.String(),
			keyIdleTimeout:               s.IdleTimeout.String(),
			keyMaxLifetime:               s.MaxLifetime.String(),
			"adopt_legacy_runners":       s.AdoptLegacyRunners,
			"value_origins":              origins,
		})
	}

	auth := map[string]any{}
	for _, name := range c.profileNames() {
		p := c.Authentication[name]
		entry := map[string]any{"type": string(p.Type), "used_by": usedBy[name]}
		switch p.Type {
		case AuthGitHubApp:
			entry["client_id"] = p.ClientID
			entry["installation_id"] = p.InstallationID
			entry["private_key_file"] = p.PrivateKeyFile
		case AuthPersonalAccessToken:
			entry["token_file"] = p.TokenFile
		}
		auth[name] = entry
	}

	out := map[string]any{
		"source":         string(c.Source),
		"infrastructure": infra,
		"global": map[string]any{
			keyMaxRunners:                    c.Global.MaxRunners,
			keyMaxConcurrentProvisioning:     c.Global.MaxConcurrentProvisioning,
			"scheduling":                     c.Global.Scheduling,
			"admission":                      map[string]any{"max_probe_slots": c.Global.MaxProbeSlots},
			"sum_of_scale_set_max_runners":   sumMax,
			"sum_of_scale_set_min_idle":      sumMinIdle,
			"scale_set_limits_exceed_global": sumMax > c.Global.MaxRunners,
		},
		keyAuthentication: auth,
		"scale_sets":      scaleSets,
	}
	if c.ConfigFile != "" {
		out["config_file"] = c.ConfigFile
	}
	return out
}
