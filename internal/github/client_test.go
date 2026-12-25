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
