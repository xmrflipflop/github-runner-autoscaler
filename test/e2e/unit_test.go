//go:build e2e

package e2e

// Offline unit tests for the E2E helpers. They need no E2E environment, no
// Docker daemon and no GitHub access (the REST client is exercised against a
// loopback httptest server):
//
//	go test -tags e2e -run TestUnit ./test/e2e/...

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/strslice"
)

func lookupFrom(m map[string]string) (func(string) (string, bool), []string) {
	environ := make([]string, 0, len(m))
	for k, v := range m {
		environ = append(environ, k+"="+v)
	}
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}, environ
}

func completeEnv() map[string]string {
	return map[string]string{
		envGitHubURL:         "https://github.com/acme/e2e-test",
		envAppClientID:       "Iv1.abc",
		envAppInstallationID: "12345",
		envAppPrivateKeyFile: "/run/secrets/e2e.pem",
		envRunnerImage:       "ghcr.io/actions/actions-runner@sha256:" + strings.Repeat("a", 64),
		envDockerHost:        "unix:///run/ci-docker/docker.sock",
		envGitHubToken:       "ghs_x",
	}
}

func TestUnitEvaluateEnvNotOptedIn(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"empty":             {},
		"unrelated vars":    {"HOME": "/root", "GITHUB_URL": "https://github.com/a/b"},
		"empty e2e values":  {envGitHubURL: "", envGitHubToken: "  "},
		"required is false": {envRequired: "false"},
	} {
		t.Run(name, func(t *testing.T) {
			lookup, environ := lookupFrom(env)
			_, optedIn, problems := evaluateEnv(lookup, environ)
			if optedIn || len(problems) != 0 {
				t.Fatalf("optedIn=%v problems=%v, want not opted in without problems", optedIn, problems)
			}
		})
	}
}

func TestUnitEvaluateEnvRequiredWithNothingSet(t *testing.T) {
	lookup, environ := lookupFrom(map[string]string{envRequired: "true"})
	_, optedIn, problems := evaluateEnv(lookup, environ)
	if !optedIn {
		t.Fatal("E2E_REQUIRED=true must opt in")
	}
	joined := strings.Join(problems, "\n")
	for _, rv := range requiredVars {
		if !strings.Contains(joined, rv.name+" is not set") {
			t.Errorf("missing prerequisite %s not reported; problems:\n%s", rv.name, joined)
		}
	}
	if len(problems) != len(requiredVars) {
		t.Errorf("got %d problems, want exactly %d (one per required variable):\n%s", len(problems), len(requiredVars), joined)
	}
}

func TestUnitEvaluateEnvPartialIsOptIn(t *testing.T) {
	// A single E2E variable opts in and every other prerequisite must be
	// named.
	lookup, environ := lookupFrom(map[string]string{envGitHubURL: "https://github.com/acme/e2e-test"})
	_, optedIn, problems := evaluateEnv(lookup, environ)
	if !optedIn {
		t.Fatal("setting E2E_GITHUB_URL must opt in")
	}
	joined := strings.Join(problems, "\n")
	if strings.Contains(joined, envGitHubURL) {
		t.Errorf("E2E_GITHUB_URL is set and valid but reported: %s", joined)
	}
	for _, want := range []string{envGitHubToken, envDockerHost, envRunnerImage, envAppClientID, envAppInstallationID, envAppPrivateKeyFile} {
		if !strings.Contains(joined, want+" is not set") {
			t.Errorf("missing %s not reported:\n%s", want, joined)
		}
	}
}

func TestUnitEvaluateEnvComplete(t *testing.T) {
	lookup, environ := lookupFrom(completeEnv())
	s, optedIn, problems := evaluateEnv(lookup, environ)
	if !optedIn || len(problems) != 0 {
		t.Fatalf("optedIn=%v problems=%v, want opted in without problems", optedIn, problems)
	}
	if s.Owner != "acme" || s.Repo != "e2e-test" || s.APIBase != "https://api.github.com" {
		t.Errorf("owner/repo/api = %q/%q/%q", s.Owner, s.Repo, s.APIBase)
	}
	if s.WorkflowFile != defaultWorkflowFile || s.WorkflowRef != defaultWorkflowRef {
		t.Errorf("defaults: workflow %q ref %q", s.WorkflowFile, s.WorkflowRef)
	}
}

func TestUnitEvaluateEnvInvalidValues(t *testing.T) {
	cases := map[string]struct {
		key, value, want string
	}{
		"org url":         {envGitHubURL, "https://github.com/acme", envGitHubURL},
		"http url":        {envGitHubURL, "http://github.com/acme/repo", envGitHubURL},
		"install id text": {envAppInstallationID, "abc", envAppInstallationID},
		"install id zero": {envAppInstallationID, "0", envAppInstallationID},
		"tcp docker host": {envDockerHost, "tcp://10.0.0.1:2376", envDockerHost},
		"workflow path":   {envWorkflowFile, ".github/workflows/e2e-job.yaml", envWorkflowFile},
		"workflow ext":    {envWorkflowFile, "e2e-job.json", envWorkflowFile},
		"ref with space":  {envWorkflowRef, "main branch", envWorkflowRef},
		"required junk":   {envRequired, "maybe", envRequired},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := completeEnv()
			env[tc.key] = tc.value
			lookup, environ := lookupFrom(env)
			_, optedIn, problems := evaluateEnv(lookup, environ)
			if !optedIn {
				t.Fatal("must be opted in")
			}
			if len(problems) != 1 || !strings.Contains(problems[0], tc.want) {
				t.Fatalf("problems=%v, want exactly one naming %s", problems, tc.want)
			}
		})
	}
}

func TestUnitParseRepoURL(t *testing.T) {
	ok := map[string][3]string{
		"https://github.com/acme/e2e":              {"acme", "e2e", "https://api.github.com"},
		"https://github.com/acme/e2e/":             {"acme", "e2e", "https://api.github.com"},
		"https://github.com/acme/e2e.git":          {"acme", "e2e", "https://api.github.com"},
		"https://GitHub.com/Acme/E2E.Repo_x":       {"Acme", "E2E.Repo_x", "https://api.github.com"},
		"https://ghes.example.com/team/e2e":        {"team", "e2e", "https://ghes.example.com/api/v3"},
		"https://ghes.example.com:8443/team/e2e":   {"team", "e2e", "https://ghes.example.com:8443/api/v3"},
		"https://octocorp.ghe.com/team/e2e-runner": {"team", "e2e-runner", "https://api.octocorp.ghe.com"},
	}
	for raw, want := range ok {
		owner, repo, api, err := parseRepoURL(raw)
		if err != nil {
			t.Errorf("%s: unexpected error %v", raw, err)
			continue
		}
		if got := [3]string{owner, repo, api}; got != want {
			t.Errorf("%s: got %v, want %v", raw, got, want)
		}
	}
	for _, raw := range []string{
		"", "github.com/acme/e2e", "http://github.com/acme/e2e", "https://github.com/acme",
		"https://github.com/enterprises/x/acme/e2e", "https://user:pw@github.com/acme/e2e",
		"https://github.com/acme/e2e?x=1", "https://github.com/acme/e2e#f", "https://github.com/acme/e%20x",
		"https://github.com/acme/..",
	} {
		if _, _, _, err := parseRepoURL(raw); err == nil {
			t.Errorf("%q: expected an error", raw)
		}
	}
}

func TestUnitMatchRunByMarker(t *testing.T) {
	runs := []workflowRun{
		{ID: 1, DisplayTitle: "e2e mdeadbeef00", Event: "workflow_dispatch"},
		{ID: 2, DisplayTitle: "e2e mdeadbeef", Event: "workflow_dispatch"},
		{ID: 3, DisplayTitle: "e2e mcafe", Event: "push"},
		{ID: 4, DisplayTitle: "something else", Name: "e2e mfeed", Event: "workflow_dispatch"},
	}
	if r, err := matchRunByMarker(runs, "mdeadbeef"); err != nil || r == nil || r.ID != 2 {
		t.Errorf("whole-word match: got %+v, %v; want run 2", r, err)
	}
	if r, err := matchRunByMarker(runs, "mcafe"); err != nil || r != nil {
		t.Errorf("non-dispatch events must not match: got %+v, %v", r, err)
	}
	if r, err := matchRunByMarker(runs, "mfeed"); err != nil || r == nil || r.ID != 4 {
		t.Errorf("name fallback: got %+v, %v; want run 4", r, err)
	}
	if r, err := matchRunByMarker(runs, "mnothing"); err != nil || r != nil {
		t.Errorf("no match must be (nil, nil): got %+v, %v", r, err)
	}
	dup := append(runs, workflowRun{ID: 9, DisplayTitle: "e2e mdeadbeef", Event: "workflow_dispatch"})
	if _, err := matchRunByMarker(dup, "mdeadbeef"); err == nil {
		t.Error("ambiguous marker must be an error")
	}
	// The same run listed twice (pagination overlap) is not ambiguous.
	twice := append(runs, runs[1])
	if r, err := matchRunByMarker(twice, "mdeadbeef"); err != nil || r == nil || r.ID != 2 {
		t.Errorf("duplicate listing: got %+v, %v", r, err)
	}
	if _, err := matchRunByMarker(runs, " "); err == nil {
		t.Error("empty marker must be an error")
	}
	if got := runTitle("mabc"); !hasWord(got, "mabc") || !strings.HasPrefix(got, "e2e ") {
		t.Errorf("runTitle(mabc) = %q", got)
	}
}

func TestUnitActiveJob(t *testing.T) {
	jobs := []workflowJob{
		{ID: 1, Status: "queued"},
		{ID: 2, Status: "in_progress"}, // not yet assigned a runner name
		{ID: 3, Status: "in_progress", RunnerName: "runner-x"},
	}
	if j := activeJob(jobs); j == nil || j.ID != 3 {
		t.Fatalf("activeJob = %+v, want job 3", j)
	}
	if j := activeJob(jobs[:2]); j != nil {
		t.Fatalf("activeJob = %+v, want nil", j)
	}
}

// TestUnitActionsAPI exercises request construction and response handling
// against a loopback server (no external network).
func TestUnitActionsAPI(t *testing.T) {
	const token = "test-token-value"
	type seenReq struct {
		method, path, query, auth, accept, version string
		body                                       map[string]any
	}
	var seen []seenReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sr := seenReq{
			method: r.Method, path: r.URL.Path, query: r.URL.RawQuery,
			auth: r.Header.Get("Authorization"), accept: r.Header.Get("Accept"),
			version: r.Header.Get("X-GitHub-Api-Version"),
		}
		if r.Body != nil {
			data, _ := io.ReadAll(r.Body)
			if len(data) > 0 {
				_ = json.Unmarshal(data, &sr.body)
			}
		}
		seen = append(seen, sr)
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/dispatches"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/workflows/e2e-job.yaml/runs"):
			_, _ = w.Write([]byte(`{"total_count":1,"workflow_runs":[{"id":77,"name":"E2E job","display_title":"e2e mabc","event":"workflow_dispatch","status":"queued","conclusion":null,"created_at":"2026-12-24T10:00:00Z","html_url":"https://github.com/acme/e2e/actions/runs/77"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/e2e/actions/runs/77":
			_, _ = w.Write([]byte(`{"id":77,"status":"completed","conclusion":"success"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/e2e/actions/runs/77/jobs":
			_, _ = w.Write([]byte(`{"total_count":1,"jobs":[{"id":5,"name":"job","status":"in_progress","conclusion":null,"runner_name":"runner-1","labels":["e2e-x"]}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/e2e/actions/runs/77/cancel":
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/e2e/actions/runs/78/cancel":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"message":"Cannot cancel a workflow run that is completed."}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		}
	}))
	defer srv.Close()

	api := newActionsAPI(e2eSettings{APIBase: srv.URL, Owner: "acme", Repo: "e2e", Token: token})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := api.dispatchWorkflow(ctx, "e2e-job.yaml", "main", map[string]string{"marker": "mabc", "runner_label": "e2e-x", "sleep_seconds": "5"}); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	d := seen[0]
	if d.path != "/repos/acme/e2e/actions/workflows/e2e-job.yaml/dispatches" || d.method != http.MethodPost {
		t.Errorf("dispatch request %s %s", d.method, d.path)
	}
	if d.auth != "Bearer "+token || d.accept != "application/vnd.github+json" || d.version != "2022-11-28" {
		t.Errorf("dispatch headers auth=%q accept=%q version=%q", d.auth, d.accept, d.version)
	}
	if d.body["ref"] != "main" {
		t.Errorf("dispatch body ref = %v", d.body["ref"])
	}
	inputs, _ := d.body["inputs"].(map[string]any)
	if inputs["marker"] != "mabc" || inputs["runner_label"] != "e2e-x" || inputs["sleep_seconds"] != "5" {
		t.Errorf("dispatch inputs = %v (values must be strings)", inputs)
	}

	since := time.Date(2026, 12, 24, 9, 55, 0, 0, time.UTC)
	runs, err := api.listDispatchRuns(ctx, "e2e-job.yaml", since)
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if q := seen[1].query; !strings.Contains(q, "event=workflow_dispatch") || !strings.Contains(q, "created=%3E%3D2026-12-24T09%3A55%3A00Z") {
		t.Errorf("list runs query = %q", q)
	}
	r, err := matchRunByMarker(runs, "mabc")
	if err != nil || r == nil || r.ID != 77 || r.Conclusion != "" {
		t.Fatalf("matched run = %+v, %v", r, err)
	}

	run, err := api.getRun(ctx, 77)
	if err != nil || run.Status != "completed" || run.Conclusion != "success" {
		t.Fatalf("getRun = %+v, %v", run, err)
	}
	jobs, err := api.listJobs(ctx, 77)
	if err != nil || len(jobs) != 1 || jobs[0].RunnerName != "runner-1" {
		t.Fatalf("listJobs = %+v, %v", jobs, err)
	}
	if err := api.cancelRun(ctx, 77); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if err := api.cancelRun(ctx, 78); !errors.Is(err, errRunNotCancellable) {
		t.Fatalf("cancel completed run: err = %v, want errRunNotCancellable", err)
	}
	_, err = api.getRun(ctx, 404)
	var apiErr *apiError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("getRun(404) err = %v, want apiError 404", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Fatal("API error leaks the token")
	}
}

func TestUnitProcStatusAndSecurityChecks(t *testing.T) {
	good := "Name:\tcat\nUmask:\t0022\nUid:\t1001\t1001\t1001\t1001\nGid:\t123\t123\t123\t123\n" +
		"CapInh:\t0000000000000000\nCapPrm:\t0000000000000000\nCapEff:\t0000000000000000\n" +
		"CapBnd:\t0000000000000000\nNoNewPrivs:\t1\nSeccomp:\t2\n"
	st := parseProcStatus(good)
	if st["Uid"] != "1001\t1001\t1001\t1001" || st["NoNewPrivs"] != "1" || st["CapEff"] != "0000000000000000" {
		t.Fatalf("parseProcStatus = %v", st)
	}

	insp := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{HostConfig: &container.HostConfig{
			CapAdd:      strslice.StrSlice{},
			CapDrop:     strslice.StrSlice{"ALL"},
			SecurityOpt: []string{"no-new-privileges:true"},
		}},
		Config: &container.Config{User: runnerUser},
	}
	if v := checkRunnerSecurity(insp, st, st); len(v) != 0 {
		t.Fatalf("hardened runner reported violations: %v", v)
	}

	bad := strings.NewReplacer(
		"Uid:\t1001\t1001\t1001\t1001", "Uid:\t0\t0\t0\t0",
		"CapEff:\t0000000000000000", "CapEff:\t00000000a80425fb",
		"NoNewPrivs:\t1", "NoNewPrivs:\t0",
	).Replace(good)
	badInsp := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{HostConfig: &container.HostConfig{
			Privileged: true,
			CapAdd:     strslice.StrSlice{"NET_ADMIN"},
		}},
		Config: &container.Config{User: "root"},
	}
	v := checkRunnerSecurity(badInsp, parseProcStatus(bad), parseProcStatus(""))
	joined := strings.Join(v, "\n")
	for _, want := range []string{"Privileged=true", "CapAdd", "CapDrop", "no-new-privileges", "Config.User",
		"exec process: Uid", "exec process: CapEff", "exec process: NoNewPrivs", "runner PID 1: Uid line missing", "runner PID 1: CapEff missing"} {
		if !strings.Contains(joined, want) {
			t.Errorf("violation %q not reported:\n%s", want, joined)
		}
	}
	if v := checkRunnerSecurity(container.InspectResponse{}, st, st); len(v) == 0 {
		t.Error("empty inspect response must be a violation, not a panic or a pass")
	}
}

// TestUnitRequireSettingsSkipsWhenNotOptedIn verifies the opt-in contract of
// the live tests in this very process: with no E2E_* variables a live test
// skips; this test only runs that assertion when the environment is clean.
func TestUnitRequireSettingsSkipsWhenNotOptedIn(t *testing.T) {
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "E2E_") {
			t.Logf("E2E environment present (%s...); not asserting skip behaviour", strings.SplitN(kv, "=", 2)[0])
			return
		}
	}
	skipped := false
	// Run requireSettings in a subtest so its Skip does not skip this test.
	t.Run("live", func(st *testing.T) {
		defer func() { skipped = st.Skipped() }()
		requireSettings(st)
	})
	if !skipped {
		t.Fatal("requireSettings must skip when no E2E_* variable is set")
	}
}

// TestUnitEvaluateEnvRequireCrossRepository verifies the mandatory
// cross-repository mode: the second repository must be configured and
// distinct after normalisation; otherwise the suite fails (never skips).
func TestUnitEvaluateEnvRequireCrossRepository(t *testing.T) {
	cases := map[string]struct {
		second string
		want   string // "" = no problem
	}{
		"configured":          {"https://github.com/acme/e2e-test-2", ""},
		"missing":             {"", envSecondGitHubURL},
		"same repository":     {"https://github.com/acme/e2e-test", envSecondGitHubURL},
		"same after normalis": {"https://WWW.GitHub.com/ACME/e2e-test/", envSecondGitHubURL},
		"other host":          {"https://ghe.example.com/acme/e2e-test-2", envSecondGitHubURL},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := completeEnv()
			env[envRequireCrossRepo] = "true"
			if tc.second != "" {
				env[envSecondGitHubURL] = tc.second
			}
			lookup, environ := lookupFrom(env)
			s, optedIn, problems := evaluateEnv(lookup, environ)
			if !optedIn || !s.RequireCrossRepo {
				t.Fatalf("optedIn=%v require=%v", optedIn, s.RequireCrossRepo)
			}
			if tc.want == "" {
				if len(problems) != 0 {
					t.Fatalf("problems = %v", problems)
				}
				return
			}
			if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), tc.want) {
				t.Fatalf("problems = %v, want one naming %s", problems, tc.want)
			}
		})
	}
	// Not required: a missing second repository is not a problem.
	lookup, environ := lookupFrom(completeEnv())
	if _, _, problems := evaluateEnv(lookup, environ); len(problems) != 0 {
		t.Fatalf("problems = %v without the requirement", problems)
	}
}

// registrationTokenServer is a loopback GitHub Enterprise Server API that
// answers every runner registration-token request with status, like
// github.com did for E2E run 52314221031 after the App secrets were replaced.
func registrationTokenServer(t *testing.T, status int) (url string, hits *atomic.Int32) {
	t.Helper()
	hits = &atomic.Int32{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v3/repos/acme/e2e-test/actions/runners/registration-token" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"message":"`+http.StatusText(status)+`","status":"`+strconv.Itoa(status)+`"}`)
	}))
	t.Cleanup(ts.Close)
	return ts.URL + "/acme/e2e-test", hits
}

// TestUnitAccessPreflightFailsFastOnDefinitiveAnswer drives the probe the
// harness uses (ListRunnerScaleSets through the real SDK client) against a
// registration-token endpoint answering 404 or 401: the check must fail at
// once with a diagnosis instead of retrying for its budget (which the
// controller's readiness wait did for 15m per test), and later tests must
// fail without another request.
func TestUnitAccessPreflightFailsFastOnDefinitiveAnswer(t *testing.T) {
	for status, hint := range map[int]string{
		http.StatusNotFound:     "does not include this repository",
		http.StatusUnauthorized: "do not belong to the same App installation",
	} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			url, hits := registrationTokenServer(t, status)
			client, err := scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
				GitHubConfigURL: url, PersonalAccessToken: "ghp_test",
			}, scaleset.WithRetry(scaleset.DefaultRetryConfig()))
			if err != nil {
				t.Fatal(err)
			}
			probes := 0
			probe := func(ctx context.Context) error {
				probes++
				_, err := client.ListRunnerScaleSets(ctx, 1)
				return err
			}
			p := &accessPreflight{budget: 5 * time.Second, interval: 5 * time.Second, results: map[string]error{}}
			start := time.Now()
			err = p.check(context.Background(), "repo", probe)
			if err == nil || !definitiveAccessError(err) {
				t.Fatalf("check = %v, want a definitive access error", err)
			}
			if probes != 1 || time.Since(start) >= p.budget {
				t.Fatalf("probes = %d after %s, want one probe and no retry wait", probes, time.Since(start))
			}
			if h := accessHint(err); !strings.Contains(h, hint) {
				t.Fatalf("hint = %q, want %q", h, hint)
			}
			requests := hits.Load()
			again := p.check(context.Background(), "repo", probe)
			if again == nil || !strings.Contains(again.Error(), "failed earlier") || !definitiveAccessError(again) {
				t.Fatalf("second check = %v, want the remembered definitive failure", again)
			}
			if probes != 1 || hits.Load() != requests {
				t.Fatalf("second check probed again (probes %d, requests %d -> %d)", probes, requests, hits.Load())
			}
		})
	}
}

// TestUnitAccessPreflightRetriesTransientFailures: failures without a
// definitive answer are retried within the budget, and a check that ran out
// of budget is not remembered (the next test checks again), while a success
// is remembered per key.
func TestUnitAccessPreflightRetriesTransientFailures(t *testing.T) {
	p := &accessPreflight{budget: 200 * time.Millisecond, interval: time.Millisecond, results: map[string]error{}}
	transient := errors.New("HTTP 503")

	calls := 0
	flaky := func(context.Context) error {
		calls++
		if calls < 3 {
			return transient
		}
		return nil
	}
	if err := p.check(context.Background(), "a", flaky); err != nil || calls != 3 {
		t.Fatalf("check = %v after %d calls, want success on the third", err, calls)
	}
	if err := p.check(context.Background(), "a", flaky); err != nil || calls != 3 {
		t.Fatalf("remembered success: check = %v, calls = %d", err, calls)
	}

	down := 0
	failing := func(context.Context) error { down++; return transient }
	err := p.check(context.Background(), "b", failing)
	if !errors.Is(err, transient) || !strings.Contains(err.Error(), "no successful answer within") || down < 2 {
		t.Fatalf("check = %v after %d calls, want retries until the budget ran out", err, down)
	}
	before := down
	if err := p.check(context.Background(), "b", failing); err == nil || down == before {
		t.Fatalf("an exhausted budget must not be remembered: check = %v, calls %d -> %d", err, before, down)
	}
}
