// Package probe implements the container-execution probe the integration
// suite runs before exercising the provisioner against a Docker daemon.
//
// The probe is deliberately independent of the Docker SDK: the Docker
// operations sit behind the small Ops interface so the ordering contract
// (create -> start -> wait -> exit-status check -> remove, with removal
// always last) is unit-testable without a daemon. The package carries no
// build tag so `go test ./...` always exercises that contract; the Docker
// implementation of Ops lives in the integration-tagged suite.
package probe

import (
	"context"
	"errors"
	"fmt"
	"regexp"
)

// Ops is the minimal set of Docker operations the probe needs.
type Ops interface {
	// Pull makes image available on the daemon.
	Pull(ctx context.Context, image string) error
	// Create creates (but does not start) a container from image and
	// returns its ID.
	Create(ctx context.Context, image, name string) (string, error)
	// Start starts the created container.
	Start(ctx context.Context, id string) error
	// Wait blocks until the container is no longer running and returns its
	// exit status.
	Wait(ctx context.Context, id string) (int64, error)
	// Remove force-removes the container. Implementations must not depend
	// on ctx still being live: the probe calls Remove after a failed or
	// cancelled run.
	Remove(ctx context.Context, id string) error
}

// Stage identifies the probe step that failed.
type Stage string

// Probe stages, in execution order.
const (
	StagePull   Stage = "pull"
	StageCreate Stage = "create"
	StageStart  Stage = "start"
	StageWait   Stage = "wait"
	StageExit   Stage = "exit"
	StageRemove Stage = "remove"
)

// Error reports which probe stage failed and why.
type Error struct {
	Stage Stage
	// ExitCode is the container exit status; meaningful only for StageExit.
	ExitCode int64
	Err      error
}

func (e *Error) Error() string {
	switch e.Stage {
	case StagePull:
		return fmt.Sprintf("probe image pull failed: %v", e.Err)
	case StageCreate:
		return fmt.Sprintf("probe container create failed: %v", e.Err)
	case StageStart:
		return fmt.Sprintf("probe container start failed: %v", e.Err)
	case StageWait:
		return fmt.Sprintf("waiting for probe container failed: %v", e.Err)
	case StageExit:
		return fmt.Sprintf("probe container exited with status %d, want 0", e.ExitCode)
	case StageRemove:
		return fmt.Sprintf("probe container remove failed: %v", e.Err)
	default:
		return fmt.Sprintf("probe stage %q failed: %v", e.Stage, e.Err)
	}
}

func (e *Error) Unwrap() error { return e.Err }

// Run executes the probe: pull image, create a container, start it, wait
// for it to exit and require exit status 0. Once a container has been
// created it is removed exactly once, after every other step has finished
// (including on failure). It returns nil only when the container ran to
// completion with status 0 and was removed. A removal failure is reported
// alongside any earlier failure, never instead of it.
func Run(ctx context.Context, ops Ops, image, name string) (err error) {
	if err := ops.Pull(ctx, image); err != nil {
		return &Error{Stage: StagePull, Err: err}
	}

	id, err := ops.Create(ctx, image, name)
	if err != nil {
		return &Error{Stage: StageCreate, Err: err}
	}
	defer func() {
		// Removal runs last and is not cancelled with the caller's context:
		// a probe that times out must still clean up its container.
		if rmErr := ops.Remove(context.WithoutCancel(ctx), id); rmErr != nil {
			err = errors.Join(err, &Error{Stage: StageRemove, Err: rmErr})
		}
	}()

	if err := ops.Start(ctx, id); err != nil {
		return &Error{Stage: StageStart, Err: err}
	}
	code, err := ops.Wait(ctx, id)
	if err != nil {
		return &Error{Stage: StageWait, Err: err}
	}
	if code != 0 {
		return &Error{Stage: StageExit, ExitCode: code}
	}
	return nil
}

// appArmorPattern matches the errors runc/the daemon report when the
// AppArmor profile cannot be loaded or applied, e.g.
// "apparmor failed to apply profile: write /proc/self/attr/apparmor/exec:
// permission denied" or "open /sys/kernel/security/apparmor/profiles:
// permission denied".
var appArmorPattern = regexp.MustCompile(`(?i)(apparmor failed to apply profile|/sys/kernel/security/apparmor|/proc/self/attr/(apparmor/)?(exec|current)|apparmor.*(permission denied|operation not permitted|profile))`)

// IsAppArmor reports whether err's text matches a known AppArmor
// profile-access failure. Only such errors may be attributed to AppArmor;
// everything else must be reported as the actual cause.
func IsAppArmor(err error) bool {
	return err != nil && appArmorPattern.MatchString(err.Error())
}

// Describe renders err for a test failure or skip message, labelling it as
// an AppArmor restriction only when the error text says so.
func Describe(err error) string {
	if err == nil {
		return "container execution probe succeeded"
	}
	if IsAppArmor(err) {
		return fmt.Sprintf("container execution blocked by AppArmor profile access: %v", err)
	}
	return fmt.Sprintf("container execution probe failed: %v", err)
}
