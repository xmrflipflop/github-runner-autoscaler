// Package github wraps the official GitHub Scale Set Client SDK for use by
// the controller: authentication, scale set discovery/creation and JIT
// runner configuration generation.
package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
)

// Client wraps *scaleset.Client for ONE scale set: it is bound to that
// scale set's registration scope and authentication profile. Every GitHub
// operation of a scale set (session, JIT configuration, status lookup,
// deregistration) goes through its own client, so an operation can never
// use another scale set's scope or credentials.
type Client struct {
	inner    *scaleset.Client
	instance string
	scaleSet config.ScaleSet
	// runners reads runner readiness (online/busy) from the REST API.
	runners *restRunners
}

// restTimeout bounds every REST runner-status call.
const restTimeout = 15 * time.Second

// Factory creates per-scale-set clients and owns the credential material
// shared between them: each private key or token file is read once, and
// installation-token caches are shared by every scale set that uses the
// same GitHub API endpoint, App and installation (and by no other). The
// cache key includes the endpoint, so credentials are never sent to a
// different GitHub host.
type Factory struct {
	registry *security.SecretRegistry
	instance string

	mu     sync.Mutex
	keys   map[string][]byte                 // private key file -> contents
	tokens map[string]*appInstallationTokens // endpoint|client|installation -> cache
	pats   map[string]string                 // token file -> token
}

// NewFactory returns a client factory. Secret material it reads is
// registered with registry for redaction.
func NewFactory(instance string, registry *security.SecretRegistry) *Factory {
	return &Factory{
		registry: registry,
		instance: instance,
		keys:     map[string][]byte{},
		tokens:   map[string]*appInstallationTokens{},
		pats:     map[string]string{},
	}
}

// TokenCaches returns the number of distinct installation-token caches
// (for tests and diagnostics).
func (f *Factory) TokenCaches() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.tokens)
}

func (f *Factory) readKey(path string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if k, ok := f.keys[path]; ok {
		return k, nil
	}
	// #nosec G304 -- the private key path is operator-provided
	// configuration; reading it is the feature.
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read GitHub App private key: %w", f.registry.RedactError(err))
	}
	// Register the key material for redaction in logs/errors.
	f.registry.Add(string(data))
	f.keys[path] = data
	return data, nil
}

// installationTokens returns the shared token cache for one endpoint, App
// and installation.
func (f *Factory) installationTokens(apiBase string, p config.AuthProfile, key []byte) (*appInstallationTokens, error) {
	cacheKey := apiBase + "|" + p.ClientID + "|" + strconv.FormatInt(p.InstallationID, 10)
	f.mu.Lock()
	defer f.mu.Unlock()
	if t, ok := f.tokens[cacheKey]; ok {
		return t, nil
	}
	t, err := newAppInstallationTokens(apiBase, p.ClientID, p.InstallationID, key, &http.Client{Timeout: restTimeout}, f.registry)
	if err != nil {
		return nil, err
	}
	f.tokens[cacheKey] = t
	return t, nil
}

func (f *Factory) readPAT(path string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t, ok := f.pats[path]; ok {
		return t, nil
	}
	// #nosec G304 -- operator-provided token file path (opt-in PAT mode).
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("failed to read PAT file: %w", f.registry.RedactError(err))
	}
	token := strings.TrimSpace(string(data))
	f.registry.Add(token)
	f.pats[path] = token
	return token, nil
}

// Client creates the scoped client of one scale set using its
// authentication profile: GitHub App authentication, or, only in legacy
// environment mode with ALLOW_PAT_AUTH=true, a personal access token read
// from a mounted file.
func (f *Factory) Client(cfg *config.Config, ss config.ScaleSet) (*Client, error) {
	profile, ok := cfg.Authentication[ss.Authentication]
	if !ok {
		return nil, fmt.Errorf("scale set %q: authentication profile %q is not defined", ss.ID, ss.Authentication)
	}
	systemInfo := scaleset.SystemInfo{
		System:    "github-runner-autoscaler",
		Subsystem: "controller",
		Version:   Version,
		CommitSHA: Commit,
	}
	opts := []scaleset.HTTPOption{scaleset.WithRetry(scaleset.DefaultRetryConfig())}
	u, err := url.Parse(ss.Scope.URL)
	if err != nil {
		return nil, fmt.Errorf("scale set %q: invalid GitHub URL: %w", ss.ID, err)
	}
	apiBase := apiBaseURL(u)

	switch profile.Type {
	case config.AuthGitHubApp:
		keyData, err := f.readKey(profile.PrivateKeyFile)
		if err != nil {
			return nil, err
		}
		client, err := scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
			GitHubConfigURL: ss.Scope.URL,
			GitHubAppAuth: scaleset.GitHubAppAuth{
				ClientID:       profile.ClientID,
				InstallationID: profile.InstallationID,
				PrivateKey:     string(keyData),
			},
			SystemInfo: systemInfo,
		}, opts...)
		if err != nil {
			return nil, fmt.Errorf("scale set %q: failed to create GitHub App client: %w", ss.ID, f.registry.RedactError(err))
		}
		tokens, err := f.installationTokens(apiBase, profile, keyData)
		if err != nil {
			return nil, err
		}
		runners, err := newRESTRunners(ss.Scope.URL, tokens, &http.Client{Timeout: restTimeout})
		if err != nil {
			return nil, err
		}
		return &Client{inner: client, instance: f.instance, scaleSet: ss, runners: runners}, nil

	case config.AuthPersonalAccessToken:
		if !cfg.AllowPATAuth || cfg.Source != config.SourceEnvironment {
			return nil, errors.New("personal access token authentication is only available in legacy environment mode with ALLOW_PAT_AUTH=true")
		}
		token, err := f.readPAT(profile.TokenFile)
		if err != nil {
			return nil, err
		}
		client, err := scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
			GitHubConfigURL:     ss.Scope.URL,
			PersonalAccessToken: token,
			SystemInfo:          systemInfo,
		}, opts...)
		if err != nil {
			return nil, fmt.Errorf("scale set %q: failed to create PAT client: %w", ss.ID, f.registry.RedactError(err))
		}
		runners, err := newRESTRunners(ss.Scope.URL, staticToken(token), &http.Client{Timeout: restTimeout})
		if err != nil {
			return nil, err
		}
		return &Client{inner: client, instance: f.instance, scaleSet: ss, runners: runners}, nil
	}
	return nil, fmt.Errorf("scale set %q: unsupported authentication type %q", ss.ID, profile.Type)
}

// ScaleSet returns the configuration of the scale set the client is bound
// to.
func (c *Client) ScaleSet() config.ScaleSet { return c.scaleSet }

// EnsureScaleSet discovers the client's scale set by name within the
// configured runner group, or creates it when absent. It validates the
// returned scale set's runner group, labels and runner update policy against
// the configured expectations. Existing scale sets are never deleted or
// recreated automatically; a mismatch fails closed so a changed or foreign
// scale set is never adopted silently.
func (c *Client) EnsureScaleSet(ctx context.Context) (*scaleset.RunnerScaleSet, error) {
	ss := c.scaleSet
	groupID, err := c.runnerGroupID(ctx, ss.RunnerGroup)
	if err != nil {
		return nil, err
	}

	existing, err := c.inner.GetRunnerScaleSet(ctx, groupID, ss.Name)
	found, err := scaleSetLookupResult(existing, err)
	if err != nil {
		return nil, fmt.Errorf("failed to look up scale set %q: %w", ss.Name, err)
	}
	if found {
		if err := validateScaleSet(existing, groupID, ss); err != nil {
			return nil, err
		}
		return existing, nil
	}

	labels := make([]scaleset.Label, 0, len(ss.EffectiveLabels()))
	for _, l := range ss.EffectiveLabels() {
		labels = append(labels, scaleset.Label{Name: l})
	}

	created, err := c.inner.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
		Name:          ss.Name,
		RunnerGroupID: groupID,
		Labels:        labels,
		RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create scale set %q: %w", ss.Name, err)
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
func validateScaleSet(ss *scaleset.RunnerScaleSet, groupID int, cfg config.ScaleSet) error {
	if ss.RunnerGroupID != groupID {
		return fmt.Errorf("scale set %q belongs to runner group %d, expected group %d (id=%d)",
			cfg.Name, ss.RunnerGroupID, groupID, ss.ID)
	}
	if !ss.RunnerSetting.DisableUpdate {
		return fmt.Errorf("scale set %q (id=%d) allows runner updates; this controller requires DisableUpdate=true so runners cannot be silently upgraded out from under it",
			cfg.Name, ss.ID)
	}
	expected := make(map[string]bool)
	for _, l := range cfg.EffectiveLabels() {
		expected[l] = true
	}
	for _, l := range ss.Labels {
		if !expected[l.Name] {
			return fmt.Errorf("scale set %q (id=%d) carries unexpected label %q; refusing to adopt a scale set whose configuration drifted",
				cfg.Name, ss.ID, l.Name)
		}
	}
	for _, l := range cfg.Labels {
		found := false
		for _, existing := range ss.Labels {
			if existing.Name == l {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("scale set %q (id=%d) is missing expected label %q; refusing to adopt a scale set whose configuration drifted",
				cfg.Name, ss.ID, l)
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

// VerifyScaleSet reports whether the remote scale set id still exists with
// the configured name. A definitive "absent" (HTTP 404, an empty response,
// or a scale set of another name under that id) returns (false, nil): the
// remote scale set was deleted or replaced. Any other failure (network,
// authentication, rate limit, server error) is returned as an error and
// proves nothing: callers keep the cached identity.
func (c *Client) VerifyScaleSet(ctx context.Context, id int) (bool, error) {
	rs, err := c.inner.GetRunnerScaleSetByID(ctx, id)
	return verifyResult(rs, err, id, c.scaleSet.Name)
}

// verifyResult classifies a GetRunnerScaleSetByID result (see
// VerifyScaleSet).
func verifyResult(rs *scaleset.RunnerScaleSet, err error, id int, name string) (bool, error) {
	if err != nil {
		if errors.Is(err, scaleset.NotFoundError) {
			return false, nil
		}
		return false, fmt.Errorf("failed to verify scale set %d: %w", id, err)
	}
	if rs == nil || rs.ID != id || !strings.EqualFold(rs.Name, name) {
		return false, nil
	}
	return true, nil
}

// MessageSession is an open message session (*scaleset.MessageSessionClient):
// the upstream listener's client plus Close, which deletes the session.
type MessageSession interface {
	GetMessage(ctx context.Context, lastMessageID, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error)
	DeleteMessage(ctx context.Context, messageID int) error
	AcquireJobs(ctx context.Context, requestIDs []int64) ([]int64, error)
	Session() scaleset.RunnerScaleSetSession
	Close(ctx context.Context) error
}

// OpenSession opens a message session for the scale set (see
// MessageSession).
func (c *Client) OpenSession(ctx context.Context, scaleSetID int, owner string) (MessageSession, error) {
	s, err := c.MessageSession(ctx, scaleSetID, owner)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// MessageSession opens a message session for the scale set.
func (c *Client) MessageSession(ctx context.Context, scaleSetID int, owner string) (*scaleset.MessageSessionClient, error) {
	session, err := c.inner.MessageSessionClient(ctx, scaleSetID, owner)
	if err != nil {
		return nil, fmt.Errorf("failed to create message session: %w", err)
	}
	return session, nil
}

// RunnerStatus returns GitHub's authoritative readiness view of a runner
// (identity exists / online / busy). Identity existence alone is not
// readiness: a JIT configuration creates the identity before the runner
// process connects. Exists=false with a nil error is authoritative.
func (c *Client) RunnerStatus(ctx context.Context, runnerName string) (RunnerStatus, error) {
	st, err := c.runners.status(ctx, runnerName)
	if err != nil {
		return RunnerStatus{}, fmt.Errorf("runner status lookup for %q failed: %w", runnerName, err)
	}
	return st, nil
}

// ErrRunnerNotOwned reports a runner identity that does not belong to the
// expected scale set; it is never deregistered.
var ErrRunnerNotOwned = errors.New("runner identity belongs to a different scale set")

// ErrRunnerBusy reports that the Actions service refused to deregister a
// runner because a job is assigned to it or running on it
// (JobStillRunningException). The runner must be preserved.
var ErrRunnerBusy = errors.New("runner has a job assigned or running")

// DeregisterRunner removes the GitHub runner identity with this name, but
// only when it belongs to scaleSetID (ownership is established from the
// scale set API, not from the name alone). It reports whether an identity
// was removed; an absent identity is not an error.
//
// Deregistration is also the upstream-supported way to withdraw a runner
// from scheduling before its container is terminated: once the identity is
// gone no job can be assigned to it, and the Actions service refuses the
// removal (ErrRunnerBusy) while a job is assigned to or running on it.
func (c *Client) DeregisterRunner(ctx context.Context, runnerName string, scaleSetID int) (bool, error) {
	ref, err := c.inner.GetRunnerByName(ctx, runnerName)
	if err != nil {
		return false, fmt.Errorf("runner lookup for %q failed: %w", runnerName, err)
	}
	if ref == nil {
		return false, nil // scaleset v0.5.0 reports "absent" as (nil, nil)
	}
	if ref.RunnerScaleSetID != scaleSetID {
		return false, fmt.Errorf("%w: runner %q (id %d) is in scale set %d, expected %d",
			ErrRunnerNotOwned, runnerName, ref.ID, ref.RunnerScaleSetID, scaleSetID)
	}
	if err := c.inner.RemoveRunner(ctx, int64(ref.ID)); err != nil {
		return false, deregisterError(runnerName, int64(ref.ID), err)
	}
	return true, nil
}

// deregisterError classifies a RemoveRunner failure: a runner with an
// assigned or running job is ErrRunnerBusy, an identity that vanished in the
// meantime is not an error, anything else is returned as is.
func deregisterError(runnerName string, id int64, err error) error {
	switch {
	case errors.Is(err, scaleset.JobStillRunningError):
		return fmt.Errorf("%w: runner %q (id %d): %w", ErrRunnerBusy, runnerName, id, err)
	case errors.Is(err, scaleset.RunnerNotFoundError):
		return nil
	default:
		return fmt.Errorf("failed to deregister runner %q (id %d): %w", runnerName, id, err)
	}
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
