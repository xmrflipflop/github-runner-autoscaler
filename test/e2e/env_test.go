//go:build e2e

package e2e

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
)

// Environment contract of the E2E suite. The package documentation in
// e2e_test.go describes each variable.
const (
	envRequired          = "E2E_REQUIRED"
	envGitHubURL         = "E2E_GITHUB_URL"
	envAppClientID       = "E2E_GITHUB_APP_CLIENT_ID"
	envAppInstallationID = "E2E_GITHUB_APP_INSTALLATION_ID"
	envAppPrivateKeyFile = "E2E_GITHUB_APP_PRIVATE_KEY_FILE"
	envRunnerImage       = "E2E_RUNNER_IMAGE"
	envDockerHost        = "E2E_DOCKER_HOST"
	envGitHubToken       = "E2E_GITHUB_TOKEN" //nolint:gosec // G101: variable name, not a credential
	envWorkflowFile      = "E2E_WORKFLOW_FILE"
	envWorkflowRef       = "E2E_WORKFLOW_REF"
	// envSecondGitHubURL optionally names a SECOND dedicated test repository
	// (same host, covered by the same App installation and token, with the
	// E2E job workflow installed). Without it the multi-scale-set test runs
	// two scale sets in the first repository and reports cross-repository
	// validation as not executed.
	envSecondGitHubURL = "E2E_SECOND_GITHUB_URL"
	// envRequireCrossRepo makes cross-repository validation mandatory:
	// E2E_SECOND_GITHUB_URL must name a distinct repository, and the
	// multi-scale-set tests fail (never skip or downgrade to one
	// repository) unless jobs executed in both repositories. Release
	// qualification runs with it set.
	envRequireCrossRepo = "E2E_REQUIRE_CROSS_REPOSITORY"

	defaultWorkflowFile = "e2e-job.yaml"
	defaultWorkflowRef  = "main"
)

// requiredVars lists every mandatory variable together with what it is for,
// so a missing prerequisite produces an actionable failure message.
var requiredVars = []struct {
	name, purpose string
}{
	{envGitHubURL, "URL of the dedicated TEST repository, e.g. https://github.com/<owner>/<repo>"},
	{envAppClientID, "client ID of the GitHub App installed on the test repository"},
	{envAppInstallationID, "installation ID of that GitHub App on the test repository"},
	{envAppPrivateKeyFile, "path to the GitHub App private key PEM file (the file is read, never the key contents in the variable)"},
	{envRunnerImage, "digest-pinned official runner image, e.g. ghcr.io/actions/actions-runner@sha256:<64 hex>"},
	{envDockerHost, "unix:// socket of a rootless Docker daemon WITH container networking, e.g. unix:///run/ci-docker/docker.sock"},
	{envGitHubToken, "token with actions:write on the test repository (workflow dispatch/cancel/status only)"},
}

// e2eSettings is the validated E2E environment.
type e2eSettings struct {
	GitHubURL         string
	AppClientID       string
	AppInstallationID string
	AppPrivateKeyFile string
	RunnerImage       string
	DockerHost        string
	Token             string
	WorkflowFile      string
	WorkflowRef       string

	Owner   string
	Repo    string
	APIBase string

	// Optional second test repository (envSecondGitHubURL).
	SecondGitHubURL string
	SecondOwner     string
	SecondRepo      string
	// RequireCrossRepo (envRequireCrossRepo) makes the second repository
	// and executed jobs in both repositories mandatory.
	RequireCrossRepo bool
}

var (
	workflowFilePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+\.ya?ml$`)
	repoSegmentPattern  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// evaluateEnv is the pure core of prerequisite handling. lookup resolves a
// single variable; environ is the full environment (KEY=VALUE) used to detect
// opt-in. The suite is opted in when E2E_REQUIRED is true or when ANY other
// E2E_* variable is non-empty. When not opted in, problems is empty and the
// caller skips. When opted in, every missing or invalid prerequisite is
// reported in problems.
func evaluateEnv(lookup func(string) (string, bool), environ []string) (e2eSettings, bool, []string) {
	get := func(k string) string {
		v, _ := lookup(k)
		return strings.TrimSpace(v)
	}

	var problems []string
	optedIn := false
	if raw := get(envRequired); raw != "" {
		req, err := strconv.ParseBool(raw)
		if err != nil {
			// An unparsable E2E_REQUIRED is itself an opt-in signal: the
			// operator clearly intended to configure the suite.
			optedIn = true
			problems = append(problems, fmt.Sprintf("%s=%q is not a boolean", envRequired, raw))
		} else if req {
			optedIn = true
		}
	}
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == envRequired || !strings.HasPrefix(k, "E2E_") {
			continue
		}
		if strings.TrimSpace(v) != "" {
			optedIn = true
			break
		}
	}
	if !optedIn {
		return e2eSettings{}, false, nil
	}

	s := e2eSettings{
		GitHubURL:         get(envGitHubURL),
		AppClientID:       get(envAppClientID),
		AppInstallationID: get(envAppInstallationID),
		AppPrivateKeyFile: get(envAppPrivateKeyFile),
		RunnerImage:       get(envRunnerImage),
		DockerHost:        get(envDockerHost),
		Token:             get(envGitHubToken),
		WorkflowFile:      get(envWorkflowFile),
		WorkflowRef:       get(envWorkflowRef),
	}
	if s.WorkflowFile == "" {
		s.WorkflowFile = defaultWorkflowFile
	}
	if s.WorkflowRef == "" {
		s.WorkflowRef = defaultWorkflowRef
	}

	for _, rv := range requiredVars {
		if get(rv.name) == "" {
			problems = append(problems, fmt.Sprintf("%s is not set: %s", rv.name, rv.purpose))
		}
	}

	if s.GitHubURL != "" {
		owner, repo, api, err := parseRepoURL(s.GitHubURL)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", envGitHubURL, err))
		} else {
			s.Owner, s.Repo, s.APIBase = owner, repo, api
		}
	}
	if s.SecondGitHubURL = get(envSecondGitHubURL); s.SecondGitHubURL != "" {
		owner, repo, api, err := parseRepoURL(s.SecondGitHubURL)
		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("%s: %v", envSecondGitHubURL, err))
		case s.APIBase != "" && api != s.APIBase:
			problems = append(problems, fmt.Sprintf("%s must be on the same GitHub host as %s", envSecondGitHubURL, envGitHubURL))
		case strings.EqualFold(owner, s.Owner) && strings.EqualFold(repo, s.Repo):
			problems = append(problems, fmt.Sprintf("%s must name a different repository than %s", envSecondGitHubURL, envGitHubURL))
		default:
			s.SecondOwner, s.SecondRepo = owner, repo
		}
	}
	if raw := get(envRequireCrossRepo); raw != "" {
		req, err := strconv.ParseBool(raw)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s=%q is not a boolean", envRequireCrossRepo, raw))
		}
		s.RequireCrossRepo = req
	}
	if s.RequireCrossRepo {
		switch {
		case s.SecondGitHubURL == "":
			problems = append(problems, fmt.Sprintf("%s=true requires %s: URL of a SECOND dedicated test repository on the same host, covered by the same GitHub App installation and token", envRequireCrossRepo, envSecondGitHubURL))
		case s.SecondOwner == "":
			// already reported above (invalid, other host or same repository)
		default:
			if a, b := normalisedScope(s.GitHubURL), normalisedScope(s.SecondGitHubURL); a == "" || a == b {
				problems = append(problems, fmt.Sprintf("%s and %s must name distinct repositories after normalisation (%q, %q)", envGitHubURL, envSecondGitHubURL, a, b))
			}
		}
	}
	if s.AppInstallationID != "" {
		if id, err := strconv.ParseInt(s.AppInstallationID, 10, 64); err != nil || id <= 0 {
			problems = append(problems, fmt.Sprintf("%s=%q must be a positive integer", envAppInstallationID, s.AppInstallationID))
		}
	}
	if s.DockerHost != "" && !strings.HasPrefix(s.DockerHost, "unix://") {
		problems = append(problems, fmt.Sprintf("%s=%q must be a unix:// socket of the rootless daemon (remote endpoints are not supported by the E2E harness)", envDockerHost, s.DockerHost))
	}
	if !workflowFilePattern.MatchString(s.WorkflowFile) {
		problems = append(problems, fmt.Sprintf("%s=%q must be a workflow file name such as e2e-job.yaml (no directories)", envWorkflowFile, s.WorkflowFile))
	}
	if strings.ContainsAny(s.WorkflowRef, " \t\n") {
		problems = append(problems, fmt.Sprintf("%s=%q must be a branch or tag name", envWorkflowRef, s.WorkflowRef))
	}
	return s, true, problems
}

// normalisedScope returns the controller's normalised registration scope
// key of a repository URL ("" when invalid), the same normalisation that
// decides whether two scale sets share a remote identity.
func normalisedScope(raw string) string {
	scope, err := config.ParseScope(raw)
	if err != nil {
		return ""
	}
	return scope.Key()
}

// parseRepoURL extracts owner and repository from a repository URL and
// derives the matching REST API base URL. Only repository URLs are accepted:
// the suite dispatches workflows, which live in a repository.
func parseRepoURL(raw string) (owner, repo, apiBase string, err error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", "", "", fmt.Errorf("not a valid URL: %w", err)
	}
	if u.Scheme != "https" {
		return "", "", "", fmt.Errorf("scheme must be https, got %q", u.Scheme)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", "", fmt.Errorf("must not contain user info, query or fragment")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", "", "", fmt.Errorf("host is empty")
	}
	path := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	parts := strings.Split(path, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", fmt.Errorf("must be a repository URL https://<host>/<owner>/<repo>, got path %q", u.Path)
	}
	for _, p := range parts {
		if !repoSegmentPattern.MatchString(p) || p == "." || p == ".." {
			return "", "", "", fmt.Errorf("invalid owner/repository segment %q", p)
		}
	}
	switch {
	case host == "github.com" || host == "www.github.com":
		apiBase = "https://api.github.com"
	case strings.HasSuffix(host, ".ghe.com"):
		// GitHub Enterprise Cloud with data residency.
		apiBase = "https://api." + host
	default:
		// GitHub Enterprise Server.
		apiBase = "https://" + u.Host + "/api/v3"
	}
	return parts[0], parts[1], apiBase, nil
}

// requireSettings applies the prerequisite policy to the process
// environment: skip when the suite is not opted in, otherwise fail with the
// complete list of missing or invalid prerequisites.
func requireSettings(t *testing.T) e2eSettings {
	t.Helper()
	s, optedIn, problems := evaluateEnv(os.LookupEnv, os.Environ())
	if !optedIn {
		t.Skip("E2E suite is opt-in: no E2E_* variables are set (see test/e2e/e2e_test.go for the required environment)")
	}
	if s.AppPrivateKeyFile != "" {
		if fi, err := os.Stat(s.AppPrivateKeyFile); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", envAppPrivateKeyFile, err))
		} else if fi.IsDir() {
			problems = append(problems, fmt.Sprintf("%s=%q is a directory, want the PEM file", envAppPrivateKeyFile, s.AppPrivateKeyFile))
		}
	}
	if len(problems) > 0 {
		t.Fatalf("E2E prerequisites missing or invalid (suite is opted in):\n  - %s", strings.Join(problems, "\n  - "))
	}
	return s
}
