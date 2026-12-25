// Package github wraps the official GitHub Scale Set Client SDK for use by
// the controller: authentication, scale set discovery/creation and JIT
// runner configuration generation.
package github

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/actions/scaleset"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
)

// Client wraps *scaleset.Client with controller-specific behaviour.
type Client struct {
	inner    *scaleset.Client
	instance string
}

// Options configures client creation.
type Options struct {
	Config   *config.Config
	Registry *security.SecretRegistry
	Logger   interface{ Info(msg string, args ...any) }
}

// New creates a Scale Set client using GitHub App authentication (default) or,
// when explicitly enabled, a personal access token read from a mounted file.
func New(ctx context.Context, cfg *config.Config, registry *security.SecretRegistry) (*Client, error) {
	systemInfo := scaleset.SystemInfo{
		System:    "github-runner-autoscaler",
		Subsystem: "controller",
		Version:   Version,
		CommitSHA: Commit,
	}

	opts := []scaleset.HTTPOption{scaleset.WithRetry(scaleset.DefaultRetryConfig())}

	if cfg.GitHubAppClientID != "" {
		keyData, err := os.ReadFile(cfg.GitHubAppPrivateKey)
		if err != nil {
			return nil, fmt.Errorf("failed to read GitHub App private key: %w", registry.RedactError(err))
		}
		// Register the key material for redaction in logs/errors.
		registry.Add(string(keyData))

		client, err := scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
			GitHubConfigURL: cfg.GitHubURL,
			GitHubAppAuth: scaleset.GitHubAppAuth{
				ClientID:       cfg.GitHubAppClientID,
				InstallationID: cfg.GitHubAppInstallID,
				PrivateKey:     string(keyData),
			},
			SystemInfo: systemInfo,
		}, opts...)
		if err != nil {
			return nil, fmt.Errorf("failed to create GitHub App client: %w", registry.RedactError(err))
		}
		return &Client{inner: client, instance: cfg.ControllerInst}, nil
	}

	if cfg.AllowPATAuth && cfg.PersonalAccessToken != "" {
		tokenData, err := os.ReadFile(cfg.PersonalAccessToken)
		if err != nil {
			return nil, fmt.Errorf("failed to read PAT file: %w", registry.RedactError(err))
		}
		token := strings.TrimSpace(string(tokenData))
		registry.Add(token)

		client, err := scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
			GitHubConfigURL:     cfg.GitHubURL,
			PersonalAccessToken: token,
			SystemInfo:          systemInfo,
		}, opts...)
		if err != nil {
			return nil, fmt.Errorf("failed to create PAT client: %w", registry.RedactError(err))
		}
		return &Client{inner: client, instance: cfg.ControllerInst}, nil
	}

	return nil, errors.New("no valid authentication configuration provided")
}

// EnsureScaleSet discovers an existing scale set by name within the
// configured runner group, or creates it when absent. It validates the
// returned scale set's runner group, labels and runner update policy against
// the configured expectations. Existing scale sets are never deleted or
// recreated automatically; a mismatch fails closed so a changed or foreign
// scale set is never adopted silently.
func (c *Client) EnsureScaleSet(ctx context.Context, cfg *config.Config) (*scaleset.RunnerScaleSet, error) {
	groupID, err := c.runnerGroupID(ctx, cfg.RunnerGroup)
	if err != nil {
		return nil, err
	}

	existing, err := c.inner.GetRunnerScaleSet(ctx, groupID, cfg.ScaleSetName)
	found, err := scaleSetLookupResult(existing, err)
	if err != nil {
		return nil, fmt.Errorf("failed to look up scale set %q: %w", cfg.ScaleSetName, err)
	}
	if found {
		if err := validateScaleSet(existing, groupID, cfg); err != nil {
			return nil, err
		}
		return existing, nil
	}

	labels := make([]scaleset.Label, 0, len(cfg.ScaleSetLabels))
	for _, l := range cfg.ScaleSetLabels {
		labels = append(labels, scaleset.Label{Name: l})
	}
	if len(labels) == 0 {
		labels = append(labels, scaleset.Label{Name: cfg.ScaleSetName})
	}

	created, err := c.inner.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
		Name:          cfg.ScaleSetName,
		RunnerGroupID: groupID,
		Labels:        labels,
		RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create scale set %q: %w", cfg.ScaleSetName, err)
	}
	return created, nil
}

// scaleSetLookupResult interprets a GetRunnerScaleSet result. In scaleset
// v0.5.0 an absent scale set is reported as (nil, nil), not as
// NotFoundError; both forms mean "absent". Any other error is returned.
func scaleSetLookupResult(ss *scaleset.RunnerScaleSet, err error) (bool, error) {
	if err != nil {
		if errors.Is(err, scaleset.NotFoundError) {
			return false, nil
		}
		return false, err
	}
	return ss != nil, nil
}

// validateScaleSet checks a discovered scale set against the configured
// ownership expectations: runner group, labels and the immutable runner
// update policy. Any mismatch is rejected rather than adopted.
func validateScaleSet(ss *scaleset.RunnerScaleSet, groupID int, cfg *config.Config) error {
	if ss.RunnerGroupID != groupID {
		return fmt.Errorf("scale set %q belongs to runner group %d, expected group %d (id=%d)",
			cfg.ScaleSetName, ss.RunnerGroupID, groupID, ss.ID)
	}
	if !ss.RunnerSetting.DisableUpdate {
		return fmt.Errorf("scale set %q (id=%d) allows runner updates; this controller requires DisableUpdate=true so runners cannot be silently upgraded out from under it",
			cfg.ScaleSetName, ss.ID)
	}
	expected := make(map[string]bool, len(cfg.ScaleSetLabels))
	for _, l := range cfg.ScaleSetLabels {
		expected[l] = true
	}
	if len(expected) == 0 {
		expected[cfg.ScaleSetName] = true
	}
	for _, l := range ss.Labels {
		if !expected[l.Name] {
			return fmt.Errorf("scale set %q (id=%d) carries unexpected label %q; refusing to adopt a scale set whose configuration drifted",
				cfg.ScaleSetName, ss.ID, l.Name)
		}
	}
	for _, l := range cfg.ScaleSetLabels {
		found := false
		for _, existing := range ss.Labels {
			if existing.Name == l {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("scale set %q (id=%d) is missing expected label %q; refusing to adopt a scale set whose configuration drifted",
				cfg.ScaleSetName, ss.ID, l)
		}
	}
	return nil
}

func (c *Client) runnerGroupID(ctx context.Context, name string) (int, error) {
	if strings.EqualFold(name, scaleset.DefaultRunnerGroup) {
		return 1, nil
	}
	group, err := c.inner.GetRunnerGroupByName(ctx, name)
	if err != nil {
		return 0, fmt.Errorf("failed to resolve runner group %q: %w", name, err)
	}
	return group.ID, nil
}

// MessageSession opens a message session for the scale set.
func (c *Client) MessageSession(ctx context.Context, scaleSetID int, owner string) (*scaleset.MessageSessionClient, error) {
	session, err := c.inner.MessageSessionClient(ctx, scaleSetID, owner)
	if err != nil {
		return nil, fmt.Errorf("failed to create message session: %w", err)
	}
	return session, nil
}

// RunnerRegistered reports whether GitHub authoritatively knows a runner
// with the given name (registered as part of this scale set). A false result
// with a nil error is authoritative: the runner is not registered (yet).
// This is the only proof that a provisioned container actually registered
// with GitHub; container startup alone is not.
func (c *Client) RunnerRegistered(ctx context.Context, runnerName string) (bool, error) {
	ref, err := c.inner.GetRunnerByName(ctx, runnerName)
	if err != nil {
		return false, fmt.Errorf("runner registration lookup for %q failed: %w", runnerName, err)
	}
	return ref != nil, nil
}

// GenerateJITConfig generates a just-in-time runner configuration for the
// given runner name. The returned encoded config is sensitive and must be
// treated as a secret.
func (c *Client) GenerateJITConfig(ctx context.Context, scaleSetID int, runnerName string) (string, error) {
	jit, err := c.inner.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{
		Name: runnerName,
	}, scaleSetID)
	if err != nil {
		return "", fmt.Errorf("failed to generate JIT config for %q: %w", runnerName, err)
	}
	return jit.EncodedJITConfig, nil
}

// RemoveRunner deregisters a runner from the scale set.
func (c *Client) RemoveRunner(ctx context.Context, runnerID int64) error {
	if err := c.inner.RemoveRunner(ctx, runnerID); err != nil {
		return fmt.Errorf("failed to remove runner %d: %w", runnerID, err)
	}
	return nil
}

// SetScaleSetID updates the system info with the active scale set ID.
func (c *Client) SetScaleSetID(id int) {
	info := c.inner.SystemInfo()
	info.ScaleSetID = id
	c.inner.SetSystemInfo(info)
}

// Inner exposes the underlying SDK client for operations not wrapped here.
func (c *Client) Inner() *scaleset.Client { return c.inner }

// Build info set via linker flags at release time.
var (
	Version = "dev"
	Commit  = "none"
)
