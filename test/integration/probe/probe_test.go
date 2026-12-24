package probe

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// Call labels recorded by fakeOps; the created container is "probe-id".
const (
	callPull   = "Pull"
	callCreate = "Create"
	callStart  = "Start:probe-id"
	callWait   = "Wait:probe-id"
	callRemove = "Remove:probe-id"
)

// fakeOps records the order of Docker operations and injects failures.
type fakeOps struct {
	calls []string

	pullErr, createErr, startErr, waitErr, removeErr error
	exitCode                                         int64
	// removeCtxErr records ctx.Err() as seen by Remove.
	removeCtxErr error
}

func (f *fakeOps) Pull(context.Context, string) error {
	f.calls = append(f.calls, callPull)
	return f.pullErr
}

func (f *fakeOps) Create(context.Context, string, string) (string, error) {
	f.calls = append(f.calls, callCreate)
	if f.createErr != nil {
		return "", f.createErr
	}
	return "probe-id", nil
}

func (f *fakeOps) Start(_ context.Context, id string) error {
	f.calls = append(f.calls, "Start:"+id)
	return f.startErr
}

func (f *fakeOps) Wait(_ context.Context, id string) (int64, error) {
	f.calls = append(f.calls, "Wait:"+id)
	return f.exitCode, f.waitErr
}

func (f *fakeOps) Remove(ctx context.Context, id string) error {
	f.calls = append(f.calls, "Remove:"+id)
	f.removeCtxErr = ctx.Err()
	return f.removeErr
}

func stageOf(t *testing.T, err error) Stage {
	t.Helper()
	var pe *Error
	if !errors.As(err, &pe) {
		t.Fatalf("error %v (%T) is not a *probe.Error", err, err)
	}
	return pe.Stage
}

// TestRunOrdering is the regression test for the old probe, which removed
// the container between create and start (so start always failed) and
// never checked the exit status.
func TestRunOrdering(t *testing.T) {
	boom := errors.New("boom")
	full := []string{callPull, callCreate, callStart, callWait, callRemove}

	tests := []struct {
		name      string
		ops       fakeOps
		wantCalls []string
		wantStage Stage // empty means success
	}{
		{
			name:      "success",
			wantCalls: full,
		},
		{
			name:      "wait fails: remove still runs last",
			ops:       fakeOps{waitErr: boom},
			wantCalls: full,
			wantStage: StageWait,
		},
		{
			name:      "start fails: remove still runs last, no wait",
			ops:       fakeOps{startErr: boom},
			wantCalls: []string{callPull, callCreate, callStart, callRemove},
			wantStage: StageStart,
		},
		{
			name:      "non-zero exit is a failure and remove runs last",
			ops:       fakeOps{exitCode: 3},
			wantCalls: full,
			wantStage: StageExit,
		},
		{
			name:      "create fails: nothing to remove",
			ops:       fakeOps{createErr: boom},
			wantCalls: []string{callPull, callCreate},
			wantStage: StageCreate,
		},
		{
			name:      "pull fails: nothing created",
			ops:       fakeOps{pullErr: boom},
			wantCalls: []string{callPull},
			wantStage: StagePull,
		},
		{
			name:      "remove failure on an otherwise successful run is reported",
			ops:       fakeOps{removeErr: boom},
			wantCalls: full,
			wantStage: StageRemove,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ops := tt.ops
			err := Run(context.Background(), &ops, "img", "probe")
			if !reflect.DeepEqual(ops.calls, tt.wantCalls) {
				t.Fatalf("call order = %v, want %v", ops.calls, tt.wantCalls)
			}
			if tt.wantStage == "" {
				if err != nil {
					t.Fatalf("Run() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Run() = nil, want %s failure", tt.wantStage)
			}
			if got := stageOf(t, err); got != tt.wantStage {
				t.Fatalf("failed stage = %s, want %s (err: %v)", got, tt.wantStage, err)
			}
		})
	}
}

func TestRunReportsRemoveFailureAlongsidePrimaryError(t *testing.T) {
	waitErr := errors.New("wait broke")
	rmErr := errors.New("remove broke")
	ops := &fakeOps{waitErr: waitErr, removeErr: rmErr}
	err := Run(context.Background(), ops, "img", "probe")
	if !errors.Is(err, waitErr) || !errors.Is(err, rmErr) {
		t.Fatalf("Run() = %v, want both the wait and the remove error", err)
	}
	// The primary cause stays first so messages lead with it.
	if got := stageOf(t, err); got != StageWait {
		t.Fatalf("first failed stage = %s, want wait", got)
	}
}

func TestRunRemovesWithLiveContextAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ops := &fakeOps{waitErr: context.Canceled}
	// Simulate the caller's deadline expiring while waiting.
	cancel()
	_ = Run(ctx, ops, "img", "probe")
	if len(ops.calls) == 0 || ops.calls[len(ops.calls)-1] != callRemove {
		t.Fatalf("remove did not run last: %v", ops.calls)
	}
	if ops.removeCtxErr != nil {
		t.Fatalf("remove received a cancelled context: %v", ops.removeCtxErr)
	}
}

func TestErrorMessagesNameTheStage(t *testing.T) {
	cause := errors.New("cause")
	for _, tt := range []struct {
		err  *Error
		want string
	}{
		{&Error{Stage: StagePull, Err: cause}, "pull failed: cause"},
		{&Error{Stage: StageCreate, Err: cause}, "create failed: cause"},
		{&Error{Stage: StageStart, Err: cause}, "start failed: cause"},
		{&Error{Stage: StageWait, Err: cause}, "waiting for probe container failed: cause"},
		{&Error{Stage: StageExit, ExitCode: 127}, "exited with status 127"},
		{&Error{Stage: StageRemove, Err: cause}, "remove failed: cause"},
	} {
		if got := tt.err.Error(); !strings.Contains(got, tt.want) {
			t.Errorf("%s: Error() = %q, want it to contain %q", tt.err.Stage, got, tt.want)
		}
	}
}

func TestIsAppArmorOnlyMatchesAppArmorErrors(t *testing.T) {
	apparmor := []string{
		`OCI runtime create failed: runc create failed: unable to start container process: error during container init: apparmor failed to apply profile: write /proc/self/attr/apparmor/exec: permission denied`,
		`open /sys/kernel/security/apparmor/profiles: permission denied`,
		`write /proc/self/attr/exec: operation not permitted`,
		`AppArmor enabled on system but the docker-default profile could not be loaded`,
	}
	other := []string{
		`Cannot connect to the Docker daemon at unix:///run/ci-docker/docker.sock. Is the docker daemon running?`,
		`Error response from daemon: Conflict. The container name "/autoscaler-integration-probe" is already in use`,
		`Error response from daemon: No such container: 0123abcd`,
		`error during connect: Get "http://%2Frun%2Fci-docker%2Fdocker.sock/v1.47/info": permission denied`,
		`toomanyrequests: You have reached your pull rate limit`,
		`probe container exited with status 1, want 0`,
	}
	for _, msg := range apparmor {
		err := &Error{Stage: StageStart, Err: errors.New(msg)}
		if !IsAppArmor(err) {
			t.Errorf("IsAppArmor(%q) = false, want true", msg)
		}
		if got := Describe(err); !strings.Contains(got, "AppArmor") {
			t.Errorf("Describe(%q) = %q, want an AppArmor label", msg, got)
		}
	}
	for _, msg := range other {
		err := errors.New(msg)
		if IsAppArmor(err) {
			t.Errorf("IsAppArmor(%q) = true, want false", msg)
		}
		got := Describe(err)
		if strings.Contains(got, "AppArmor") {
			t.Errorf("Describe(%q) = %q, must not mention AppArmor", msg, got)
		}
		if !strings.Contains(got, msg) {
			t.Errorf("Describe(%q) = %q, must include the actual error", msg, got)
		}
	}
	if IsAppArmor(nil) {
		t.Error("IsAppArmor(nil) = true")
	}
}
