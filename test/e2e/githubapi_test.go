//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// actionsAPI is a minimal GitHub REST client for the Actions endpoints the
// suite needs: workflow dispatch, run lookup, status, cancellation and jobs.
// It deliberately uses net/http only and a token restricted to the TEST
// repository; it never touches scale sets or runners (those go through the
// Scale Set client used by the controller).
type actionsAPI struct {
	base       string // REST API base, e.g. https://api.github.com
	owner      string
	repo       string
	token      string
	httpClient *http.Client
	// requestTimeout bounds every single request independently of the
	// caller's (usually much longer) polling context.
	requestTimeout time.Duration
}

func newActionsAPI(s e2eSettings) *actionsAPI {
	return newActionsAPIFor(s, s.Owner, s.Repo)
}

// newActionsAPIFor returns the API helper for another test repository on
// the same host (the token must cover it).
func newActionsAPIFor(s e2eSettings, owner, repo string) *actionsAPI {
	return &actionsAPI{
		base:           s.APIBase,
		owner:          owner,
		repo:           repo,
		token:          s.Token,
		httpClient:     &http.Client{Timeout: 60 * time.Second},
		requestTimeout: 30 * time.Second,
	}
}

// Workflow run/job status and conclusion values used by the suite.
const (
	eventWorkflowDispatch = "workflow_dispatch"
	statusCompleted       = "completed"
	statusInProgress      = "in_progress"
	conclusionSuccess     = "success"
	conclusionCancelled   = "cancelled"
)

// workflowRun is the subset of the workflow run object the suite uses.
type workflowRun struct {
	ID           int64     `json:"id"`
	Name         string    `json:"name"`
	DisplayTitle string    `json:"display_title"`
	Event        string    `json:"event"`
	Status       string    `json:"status"`     // queued, in_progress, completed, ...
	Conclusion   string    `json:"conclusion"` // success, failure, cancelled, ... ("" while running)
	CreatedAt    time.Time `json:"created_at"`
	HTMLURL      string    `json:"html_url"`
}

// workflowJob is the subset of the workflow job object the suite uses.
type workflowJob struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Status      string    `json:"status"`
	Conclusion  string    `json:"conclusion"`
	RunnerName  string    `json:"runner_name"`
	Labels      []string  `json:"labels"`
	CreatedAt   time.Time `json:"created_at"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
}

// errRunNotCancellable is returned by cancelRun when GitHub reports the run
// can no longer be cancelled (HTTP 409, typically already completed).
var errRunNotCancellable = errors.New("workflow run cannot be cancelled (already completed?)")

// apiError is a non-success REST response.
type apiError struct {
	Method string
	Path   string
	Status int
	Body   string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("GitHub API %s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Body)
}

func (a *actionsAPI) repoPath(format string, args ...any) string {
	return fmt.Sprintf("/repos/%s/%s", url.PathEscape(a.owner), url.PathEscape(a.repo)) + fmt.Sprintf(format, args...)
}

// do performs one request with a per-request timeout. The token is sent only
// in the Authorization header and never appears in errors.
func (a *actionsAPI) do(ctx context.Context, method, path string, query url.Values, body any, out any, okStatus ...int) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, a.requestTimeout)
	defer cancel()

	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		reader = bytes.NewReader(data)
	}
	target := strings.TrimRight(a.base, "/") + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "github-runner-autoscaler-e2e")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("GitHub API %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("GitHub API %s %s: reading body: %w", method, path, err)
	}

	ok := false
	for _, s := range okStatus {
		if resp.StatusCode == s {
			ok = true
			break
		}
	}
	if !ok {
		snippet := string(data)
		if len(snippet) > 512 {
			snippet = snippet[:512] + "..."
		}
		return resp.StatusCode, &apiError{Method: method, Path: path, Status: resp.StatusCode, Body: snippet}
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("GitHub API %s %s: decoding response: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}

// dispatchWorkflow triggers a workflow_dispatch event. Input values are
// strings, as required by the API.
func (a *actionsAPI) dispatchWorkflow(ctx context.Context, workflowFile, ref string, inputs map[string]string) error {
	body := map[string]any{"ref": ref, "inputs": inputs}
	// 204 is the documented response; 200 is accepted for API versions
	// that return run details.
	_, err := a.do(ctx, http.MethodPost,
		a.repoPath("/actions/workflows/%s/dispatches", url.PathEscape(workflowFile)),
		nil, body, nil, http.StatusNoContent, http.StatusOK)
	return err
}

// listDispatchRuns lists workflow_dispatch runs of workflowFile created at or
// after since.
func (a *actionsAPI) listDispatchRuns(ctx context.Context, workflowFile string, since time.Time) ([]workflowRun, error) {
	q := url.Values{}
	q.Set("event", eventWorkflowDispatch)
	q.Set("created", ">="+since.UTC().Format(time.RFC3339))
	q.Set("per_page", "100")
	var out struct {
		TotalCount   int           `json:"total_count"`
		WorkflowRuns []workflowRun `json:"workflow_runs"`
	}
	_, err := a.do(ctx, http.MethodGet,
		a.repoPath("/actions/workflows/%s/runs", url.PathEscape(workflowFile)),
		q, nil, &out, http.StatusOK)
	return out.WorkflowRuns, err
}

func (a *actionsAPI) getRun(ctx context.Context, runID int64) (*workflowRun, error) {
	var run workflowRun
	if _, err := a.do(ctx, http.MethodGet, a.repoPath("/actions/runs/%d", runID), nil, nil, &run, http.StatusOK); err != nil {
		return nil, err
	}
	return &run, nil
}

// cancelRun requests cancellation. A 409 (run not cancellable) maps to
// errRunNotCancellable so callers can treat an already completed run
// explicitly.
func (a *actionsAPI) cancelRun(ctx context.Context, runID int64) error {
	status, err := a.do(ctx, http.MethodPost, a.repoPath("/actions/runs/%d/cancel", runID), nil, nil, nil, http.StatusAccepted)
	if status == http.StatusConflict {
		return errRunNotCancellable
	}
	return err
}

func (a *actionsAPI) listJobs(ctx context.Context, runID int64) ([]workflowJob, error) {
	q := url.Values{}
	q.Set("filter", "latest")
	q.Set("per_page", "100")
	var out struct {
		Jobs []workflowJob `json:"jobs"`
	}
	_, err := a.do(ctx, http.MethodGet, a.repoPath("/actions/runs/%d/jobs", runID), q, nil, &out, http.StatusOK)
	return out.Jobs, err
}

// runTitle is the run-name produced by examples/workflows/e2e-job.yaml for a
// marker: `run-name: e2e ${{ inputs.marker }}`.
func runTitle(marker string) string { return "e2e " + marker }

// matchRunByMarker selects the single workflow_dispatch run whose display
// title (or name) contains marker as a whole whitespace-separated word.
// Whole-word matching prevents a marker from matching a longer marker that
// shares its prefix. It returns (nil, nil) when no run matches yet and an
// error when the marker is ambiguous.
func matchRunByMarker(runs []workflowRun, marker string) (*workflowRun, error) {
	if strings.TrimSpace(marker) == "" {
		return nil, errors.New("empty marker")
	}
	var found []workflowRun
	seen := map[int64]bool{}
	for _, r := range runs {
		if r.Event != "" && r.Event != eventWorkflowDispatch {
			continue
		}
		if seen[r.ID] {
			continue
		}
		if hasWord(r.DisplayTitle, marker) || hasWord(r.Name, marker) {
			seen[r.ID] = true
			found = append(found, r)
		}
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return &found[0], nil
	default:
		ids := make([]string, 0, len(found))
		for _, r := range found {
			ids = append(ids, strconv.FormatInt(r.ID, 10))
		}
		return nil, fmt.Errorf("marker %q matches %d runs (%s); markers must be unique", marker, len(found), strings.Join(ids, ", "))
	}
}

func hasWord(s, word string) bool {
	for _, f := range strings.Fields(s) {
		if f == word {
			return true
		}
	}
	return false
}

// activeJob returns the first job of a run that is in progress on a named
// runner, or nil.
func activeJob(jobs []workflowJob) *workflowJob {
	for i := range jobs {
		if jobs[i].Status == statusInProgress && jobs[i].RunnerName != "" {
			return &jobs[i]
		}
	}
	return nil
}
