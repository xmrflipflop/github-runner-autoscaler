package github

import (
	"errors"
	"fmt"
	"testing"

	"github.com/actions/scaleset"
)

// scaleset v0.5.0 GetRunnerScaleSet reports an absent scale set as
// (nil, nil). Treating that as "found" dereferenced a nil scale set on the
// first start against a repository without the scale set (E2E run
// 51690116628).
func TestScaleSetLookupResult(t *testing.T) {
	other := errors.New("boom")
	cases := []struct {
		name      string
		ss        *scaleset.RunnerScaleSet
		err       error
		wantFound bool
		wantErr   error
	}{
		{name: "absent as nil, nil", ss: nil, err: nil, wantFound: false},
		{name: "absent as NotFoundError", err: fmt.Errorf("lookup: %w", scaleset.NotFoundError), wantFound: false},
		{name: "present", ss: &scaleset.RunnerScaleSet{ID: 7}, wantFound: true},
		{name: "other error", err: other, wantErr: other},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			found, err := scaleSetLookupResult(tc.ss, tc.err)
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if found != tc.wantFound {
				t.Fatalf("found = %v, want %v", found, tc.wantFound)
			}
		})
	}
}

// TestDeregisterErrorClassification verifies that the Actions service's
// refusal to remove a runner with an assigned or running job
// (JobStillRunningException) is reported as ErrRunnerBusy, so the
// controller preserves the runner, and that a vanished identity is not an
// error.
func TestDeregisterErrorClassification(t *testing.T) {
	busy := deregisterError("r", 1, fmt.Errorf("remove: %w: still running", scaleset.JobStillRunningError))
	if !errors.Is(busy, ErrRunnerBusy) {
		t.Fatalf("JobStillRunningError must map to ErrRunnerBusy, got %v", busy)
	}
	if err := deregisterError("r", 1, fmt.Errorf("remove: %w", scaleset.RunnerNotFoundError)); err != nil {
		t.Fatalf("a vanished identity is not an error, got %v", err)
	}
	other := errors.New("boom")
	if err := deregisterError("r", 1, other); !errors.Is(err, other) || errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("other errors must be returned unclassified, got %v", err)
	}
}

// TestVerifyResult verifies only definitive answers invalidate a cached
// remote scale set identity; transient failures never do.
func TestVerifyResult(t *testing.T) {
	ok := &scaleset.RunnerScaleSet{ID: 7, Name: "ci"}
	cases := []struct {
		name    string
		rs      *scaleset.RunnerScaleSet
		err     error
		exists  bool
		wantErr bool
	}{
		{"exists", ok, nil, true, false},
		{"name differs only in case", &scaleset.RunnerScaleSet{ID: 7, Name: "CI"}, nil, true, false},
		{"not found", nil, fmt.Errorf("request failed: %w", scaleset.NotFoundError), false, false},
		{"empty response", nil, nil, false, false},
		{"replaced under the id by another name", &scaleset.RunnerScaleSet{ID: 7, Name: "other"}, nil, false, false},
		{"network error", nil, errors.New("connection reset"), false, true},
		{"unauthorized", nil, fmt.Errorf("x: %w", scaleset.UnauthorizedError), false, true},
		{"rate limited", nil, &scaleset.RateLimitError{StatusCode: 429}, false, true},
	}
	for _, tc := range cases {
		exists, err := verifyResult(tc.rs, tc.err, 7, "ci")
		if exists != tc.exists || (err != nil) != tc.wantErr {
			t.Errorf("%s: exists=%v err=%v, want exists=%v err=%v", tc.name, exists, err, tc.exists, tc.wantErr)
		}
	}
}
