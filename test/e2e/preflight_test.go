//go:build e2e

package e2e

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/actions/scaleset"
)

// GitHub access preflight. The controller retries a failed scale set
// registration with backoff (correct in production: the installation can be
// fixed while it runs), so before this check a credential or installation
// problem made EVERY test wait the full readyTimeout and the suite ran into
// the go test -timeout (E2E run 52314221031: HTTP 404 from the
// registration-token endpoint after the App secrets were replaced; eight
// tests failed after 15m each and the ninth was killed at 120m without a
// diagnosis).
const (
	// accessProbeBudget bounds the retries of non-definitive failures
	// (network, rate limit, server errors) of one check.
	accessProbeBudget   = 2 * time.Minute
	accessProbeInterval = 10 * time.Second
)

// accessPreflight checks once per test binary and (repository, App,
// installation) that the Scale Set API answers, before any controller is
// started. Successes and definitive failures are remembered, so later tests
// pass the check without a request or fail immediately with the first
// diagnosis; non-definitive failures are re-checked by the next test.
type accessPreflight struct {
	budget   time.Duration
	interval time.Duration

	mu      sync.Mutex // held across the probe: one probe per key at a time
	results map[string]error
}

var githubAccess = &accessPreflight{budget: accessProbeBudget, interval: accessProbeInterval, results: map[string]error{}}

func (p *accessPreflight) check(ctx context.Context, key string, probe func(context.Context) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err, done := p.results[key]; done {
		if err != nil {
			return fmt.Errorf("failed earlier in this run, not retried: %w", err)
		}
		return nil
	}
	err := p.run(ctx, probe)
	if err == nil || definitiveAccessError(err) {
		p.results[key] = err
	}
	return err
}

func (p *accessPreflight) run(ctx context.Context, probe func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, p.budget)
	defer cancel()
	for attempt := 1; ; attempt++ {
		err := probe(ctx)
		if err == nil || definitiveAccessError(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("no successful answer within %s (%d attempts): %w", p.budget, attempt, err)
		case <-time.After(p.interval):
		}
	}
}

// definitiveAccessError reports a failure that retrying cannot fix: GitHub
// answered 404 or 401 (the SDK types both).
func definitiveAccessError(err error) bool {
	return errors.Is(err, scaleset.NotFoundError) || errors.Is(err, scaleset.UnauthorizedError)
}

// accessHint explains a failed check in terms of the E2E configuration.
func accessHint(err error) string {
	switch {
	case errors.Is(err, scaleset.NotFoundError):
		return "HTTP 404: the App installation does not include this repository, or the App lacks the repository permission " +
			"Administration: Read & write. Add the repository to the installation named by " + envAppInstallationID +
			", or correct the e2e environment secrets (" + envAppClientID + ", " + envAppInstallationID +
			", private key) so they name the installation that covers it"
	case errors.Is(err, scaleset.UnauthorizedError):
		return "HTTP 401: " + envAppClientID + ", " + envAppInstallationID + " and the private key do not belong to the same App installation"
	}
	return "GitHub did not answer successfully"
}

// requireGitHubAccess fails the test unless the scale set's App
// installation can use the Scale Set API in its repository. The probe lists
// the scale sets of the Default runner group (ID 1, as gh.Client resolves
// it), which takes the controller's first authenticated path (registration
// token -> Actions service admin connection); an empty list is a valid
// answer, so any error is an access failure, never "absent".
func (h *harness) requireGitHubAccess(ss *harnessScaleSet) {
	cfg, _ := h.cfg.ScaleSet(ss.id)
	profile := h.cfg.Authentication[cfg.Authentication]
	key := cfg.Scope.Key() + "|" + profile.ClientID + "|" + strconv.FormatInt(profile.InstallationID, 10)
	err := githubAccess.check(context.Background(), key, func(ctx context.Context) error {
		_, err := ss.admin.Inner().ListRunnerScaleSets(ctx, 1)
		return err
	})
	if err != nil {
		_ = h.docker.Close()
		h.t.Fatalf("GitHub access preflight for scale set %q (%s, installation %d): %s: %v",
			ss.id, ss.url, profile.InstallationID, accessHint(err), err)
	}
}
