package github

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
)

// RunnerStatus is GitHub's authoritative view of one runner, from the REST
// runners API. It distinguishes identity from readiness:
//
//   - Exists: a server-side runner identity exists. GenerateJitRunnerConfig
//     creates the identity (status "offline") before any runner process
//     runs, so existence alone proves nothing about readiness.
//   - Online: the runner process is connected to GitHub.
//   - Busy: the runner is executing a job.
//
// The scale set SDK's runner reference carries none of the readiness fields
// (verified against scaleset v0.5.0 and the live API), so readiness comes
// from REST, authenticated with the same credentials.
type RunnerStatus struct {
	Exists bool
	ID     int64
	Online bool
	Busy   bool
}

// Ready reports whether the runner is connected and idle (waiting for a job).
func (s RunnerStatus) Ready() bool { return s.Exists && s.Online && !s.Busy }

// tokenSource returns a bearer token for the GitHub REST API.
type tokenSource interface {
	token(ctx context.Context) (string, error)
}

// restRunners looks up runners through the GitHub REST API
// (GET {api}/repos/{owner}/{repo}/actions/runners?name=... or the
// organisation equivalent). The required permission is the one the
// controller already needs: repository Administration (read) or the
// organisation's Self-hosted runners (read).
type restRunners struct {
	apiBase string // e.g. https://api.github.com
	scope   string // e.g. /repos/owner/repo or /orgs/org
	tokens  tokenSource
	http    *http.Client
}

// newRESTRunners derives the REST API base and runner scope from the
// configured GitHub URL. Enterprise URLs are rejected: enterprise-level
// registration is not supported by this controller.
func newRESTRunners(githubURL string, tokens tokenSource, httpClient *http.Client) (*restRunners, error) {
	u, err := url.Parse(githubURL)
	if err != nil {
		return nil, fmt.Errorf("invalid GitHub URL: %w", err)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	var scope string
	switch {
	case len(parts) >= 1 && strings.EqualFold(parts[0], "enterprises"):
		return nil, errors.New("enterprise-level runner registration is not supported")
	case len(parts) == 1 && parts[0] != "":
		scope = "/orgs/" + url.PathEscape(parts[0])
	case len(parts) == 2:
		scope = "/repos/" + url.PathEscape(parts[0]) + "/" + url.PathEscape(parts[1])
	default:
		return nil, fmt.Errorf("GitHub URL %q does not name an organisation or repository", githubURL)
	}
	return &restRunners{apiBase: apiBaseURL(u), scope: scope, tokens: tokens, http: httpClient}, nil
}

// apiBaseURL maps a GitHub web URL to its REST API base: github.com ->
// api.github.com, GHE.com (<sub>.ghe.com) -> api.<sub>.ghe.com, GitHub
// Enterprise Server -> <host>/api/v3.
func apiBaseURL(u *url.URL) string {
	host := strings.ToLower(u.Host)
	switch {
	case host == "github.com" || host == "www.github.com":
		return "https://api.github.com"
	case strings.HasSuffix(host, ".ghe.com"):
		return "https://api." + host
	default:
		return "https://" + host + "/api/v3"
	}
}

// status returns the REST view of the runner with exactly this name. A
// missing runner is reported as Exists=false with a nil error; any API
// failure is an error (never "absent").
func (r *restRunners) status(ctx context.Context, name string) (RunnerStatus, error) {
	tok, err := r.tokens.token(ctx)
	if err != nil {
		return RunnerStatus{}, err
	}
	q := url.Values{"name": {name}, "per_page": {"100"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.apiBase+r.scope+"/actions/runners?"+q.Encode(), nil)
	if err != nil {
		return RunnerStatus{}, err
	}
	setRESTHeaders(req, tok)
	resp, err := r.http.Do(req)
	if err != nil {
		return RunnerStatus{}, fmt.Errorf("runner status request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return RunnerStatus{}, fmt.Errorf("runner status request returned HTTP %d", resp.StatusCode)
	}
	var body struct {
		Runners []struct {
			ID     int64  `json:"id"`
			Name   string `json:"name"`
			Status string `json:"status"`
			Busy   bool   `json:"busy"`
		} `json:"runners"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return RunnerStatus{}, fmt.Errorf("decoding runner status: %w", err)
	}
	for _, rr := range body.Runners {
		if rr.Name == name { // the name filter is not guaranteed to be exact
			return RunnerStatus{Exists: true, ID: rr.ID, Online: rr.Status == "online", Busy: rr.Busy}, nil
		}
	}
	return RunnerStatus{}, nil
}

func setRESTHeaders(req *http.Request, token string) {
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
}

// staticToken is a personal access token (opt-in PAT mode).
type staticToken string

func (s staticToken) token(context.Context) (string, error) { return string(s), nil }

// appInstallationTokens mints and caches GitHub App installation access
// tokens (POST /app/installations/{id}/access_tokens, authenticated with a
// short-lived RS256 JWT). Tokens are registered as transient secrets so they
// are redacted from logs for longer than they are valid.
type appInstallationTokens struct {
	apiBase        string
	clientID       string
	installationID int64
	key            *rsa.PrivateKey
	http           *http.Client
	registry       *security.SecretRegistry
	now            func() time.Time

	mu      sync.Mutex
	cached  string
	expires time.Time
}

func newAppInstallationTokens(apiBase, clientID string, installationID int64, pemKey []byte, httpClient *http.Client, registry *security.SecretRegistry) (*appInstallationTokens, error) {
	block, _ := pem.Decode(pemKey)
	if block == nil {
		return nil, errors.New("GitHub App private key is not PEM encoded")
	}
	var key *rsa.PrivateKey
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		key = k
	} else if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("GitHub App private key is not an RSA key")
		}
		key = rk
	} else {
		return nil, errors.New("GitHub App private key cannot be parsed")
	}
	return &appInstallationTokens{
		apiBase: apiBase, clientID: clientID, installationID: installationID,
		key: key, http: httpClient, registry: registry, now: time.Now,
	}, nil
}

// tokenRefreshMargin renews installation tokens well before they expire.
const tokenRefreshMargin = 5 * time.Minute

func (a *appInstallationTokens) token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if a.cached != "" && now.Before(a.expires.Add(-tokenRefreshMargin)) {
		return a.cached, nil
	}
	appJWT, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iat": now.Add(-time.Minute).Unix(), // clock-skew allowance (GitHub docs)
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": a.clientID,
	}).SignedString(a.key)
	if err != nil {
		return "", fmt.Errorf("signing GitHub App JWT: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/app/installations/%d/access_tokens", a.apiBase, a.installationID), nil)
	if err != nil {
		return "", err
	}
	setRESTHeaders(req, appJWT)
	resp, err := a.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("installation token request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("installation token request returned HTTP %d", resp.StatusCode)
	}
	var body struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil || body.Token == "" {
		return "", errors.New("installation token response is invalid")
	}
	a.registry.AddTransient(body.Token)
	a.cached, a.expires = body.Token, body.ExpiresAt
	return a.cached, nil
}
