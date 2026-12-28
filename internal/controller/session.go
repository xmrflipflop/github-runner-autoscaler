package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
)

// messageSession is an open message session of one scale set.
type messageSession interface {
	listener.Client
	Close(ctx context.Context) error
}

// sessionHealthyAfter is how long a session must have run for the
// reconnect backoff to reset.
const sessionHealthyAfter = 5 * time.Minute

// scaleSetRegistrationTimeout bounds one discovery/creation of a remote
// scale set (several GitHub calls).
const scaleSetRegistrationTimeout = 2 * time.Minute

// SessionBackoff is the bounded exponential reconnect delay with jitter
// after a scale set's session ended: 1s doubling up to 5 minutes, plus up
// to 25% jitter so scale sets that failed together do not reconnect in
// lockstep.
func SessionBackoff(attempt int) time.Duration {
	const (
		base    = time.Second
		ceiling = 5 * time.Minute
	)
	d := time.Duration(float64(base) * math.Pow(2, math.Min(float64(max(attempt-1, 0)), 10)))
	if d > ceiling {
		d = ceiling
	}
	jitter := time.Duration(rand.Int63n(int64(d)/4 + 1)) //nolint:gosec // jitter need not be cryptographic
	return d + jitter
}

// scaleSetVerifier checks whether a cached remote scale set still exists
// (*gh.Client.VerifyScaleSet). (false, nil) is a definitive "deleted or
// replaced"; an error proves nothing.
type scaleSetVerifier interface {
	VerifyScaleSet(ctx context.Context, id int) (bool, error)
}

// supervise keeps one scale set connected to GitHub until ctx is canceled.
// A failed registration, a failed session or a listener that stopped (any
// Scale error stops the upstream listener) only affects this scale set: its
// runners stay tracked and counted, the other scale sets keep running, and
// the supervisor reconnects after a bounded exponential backoff with
// jitter. Local capacity reservations are records in the tracker, so they
// survive session replacement.
func (m *Manager) supervise(ctx context.Context, c *Controller) {
	attempt := 0
	for {
		started := time.Now()
		err := m.runSession(ctx, c)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) >= sessionHealthyAfter {
			attempt = 0
		}
		attempt++
		delay := m.sessionBackoff(attempt)
		c.markSessionDown(err)
		if err != nil {
			m.verifyRemote(ctx, c)
		}
		msg := "<nil>"
		if err != nil {
			msg = c.registry.RedactError(err).Error()
		}
		c.logger.Warn("GitHub message session ended; this scale set reconnects, others are unaffected",
			slog.String("error", msg),
			slog.Int("attempt", attempt),
			slog.String("retry_in", delay.String()))
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// verifyRemote runs after a session of a resolved scale set failed: when
// GitHub definitively reports the cached remote scale set deleted or
// replaced, the identity is invalidated (inside the event loop) so the next
// attempt re-resolves it instead of reconnecting to an obsolete ID forever.
// Transient failures (network, authentication, rate limits) never
// invalidate anything.
func (m *Manager) verifyRemote(ctx context.Context, c *Controller) {
	id := c.ScaleSetID()
	if id == 0 || c.verifier == nil {
		return
	}
	vctx, cancel := context.WithTimeout(ctx, githubCallTimeout)
	exists, err := c.verifier.VerifyScaleSet(vctx, id)
	cancel()
	if err != nil {
		c.logger.Warn("could not verify the remote scale set after the session ended; keeping its identity",
			slog.Int("scale_set_id", id), slog.String("error", c.registry.RedactError(err).Error()))
		return
	}
	if exists {
		return
	}
	_ = m.do(ctx, opControl, func() error { c.invalidateRemote(id); return nil })
}

// runSession resolves the remote scale set (once), opens a message session
// and runs the official listener until it returns.
func (m *Manager) runSession(ctx context.Context, c *Controller) error {
	if c.ScaleSetID() == 0 {
		if c.resolver == nil {
			return errors.New("no GitHub client to resolve the scale set")
		}
		regCtx, cancel := context.WithTimeout(ctx, scaleSetRegistrationTimeout)
		rs, err := c.resolver.EnsureScaleSet(regCtx)
		cancel()
		if err != nil {
			c.metrics.IncGitHubFailure()
			err = fmt.Errorf("scale set registration failed: %w", err)
			c.setResolveError(err)
			return err
		}
		if err := m.do(ctx, opControl, func() error { return c.resolve(ctx, rs) }); err != nil {
			c.setResolveError(err)
			return err
		}
	}

	session, err := m.openSession(ctx, c)
	if err != nil {
		c.metrics.IncGitHubFailure()
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := session.Close(closeCtx); err != nil && !errors.Is(err, context.Canceled) {
			c.logger.Warn("failed to close message session", slog.String("error", c.registry.RedactError(err).Error()))
		}
	}()
	gen := c.setSession(session)
	defer c.setSession(nil)

	l, err := listener.New(&observedSession{Client: session, ctrl: c, gen: gen}, listener.Config{
		ScaleSetID: c.ScaleSetID(),
		MaxRunners: c.Advertised(),
		Logger:     c.logger.With("component", "listener"),
	})
	if err != nil {
		return fmt.Errorf("failed to create listener: %w", err)
	}
	c.setAdvertiser(l)
	defer c.setAdvertiser(nil)
	err = l.Run(ctx, &scaler{c: c, gen: gen})
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil
	}
	return err
}

// githubSession opens a message session through the scale set's GitHub
// client.
func (m *Manager) githubSession(ctx context.Context, c *Controller) (messageSession, error) {
	if c.sessions == nil {
		return nil, errors.New("no GitHub client to open a message session")
	}
	// The session owner identifies this controller's listener. Legacy
	// environment mode keeps the 1.x owner (the instance ID).
	owner := m.cfg.ControllerInst
	if m.cfg.Source != config.SourceEnvironment {
		owner = m.cfg.ControllerInst + "-" + c.ss.ID
	}
	s, err := c.sessions.OpenSession(ctx, c.ScaleSetID(), owner)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// scaler adapts a scale set's Controller to listener.Scaler: every message
// is processed by the shared event loop, tagged with the generation of the
// session that delivered it.
type scaler struct {
	c   *Controller
	gen uint64
}

func (s *scaler) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	return s.c.mgr.do(ctx, opMessage, func() error { return s.c.handleMessageGen(ctx, s.gen, msg) })
}

// setSession installs (or, with nil, removes) the scale set's message
// session. Every new session starts a new generation and invalidates the
// cached demand: statistics of the previous session must not drive
// provisioning or retirement, so demand is unknown until the new session's
// initial statistics were processed by the event loop. Physical runner
// accounting and provisioning records are untouched. The session is
// reported healthy only once those initial statistics were processed.
// The outstanding poll commitment ends (through the admission coordinator).
func (c *Controller) setSession(s listener.Client) uint64 {
	c.mgr.admission.lock()
	defer c.mgr.admission.unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.session = s
	c.polling = false
	c.delivering = false
	// Demand of the previous (or ended) session is never used again.
	c.lastStats = nil
	if s != nil {
		c.sessionGen++
		c.sessionDown = false
		c.sessionOK = false
		c.sessionError = ""
	} else {
		// The listener returned: no session until the supervisor opened a
		// new one (Close may still take a while).
		c.sessionDown = true
	}
	return c.sessionGen
}

// markSessionDown records that the scale set has no usable session. Its
// cached demand is invalidated (no new scheduling decision may use it);
// existing runners and reservations are preserved.
func (c *Controller) markSessionDown(err error) {
	c.mgr.admission.lock()
	defer c.mgr.admission.unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessionDown = true
	c.sessionOK = false
	c.lastStats = nil
	c.polling = false
	c.delivering = false
	if err != nil {
		c.sessionError = c.registry.RedactError(err).Error()
	}
}

// beginPoll is called when a long poll is issued: it returns the capacity
// to advertise (the scheduler's latest decision) and records it as the
// outstanding poll's commitment. Both happen under the admission
// coordinator, so a poll never starts between a scheduling pass's snapshot
// and its advertisement update: it either is in the snapshot (and its
// capacity stays committed) or carries the new advertisement. The long
// poll itself runs after the coordinator was released.
func (c *Controller) beginPoll() int {
	c.mgr.admission.lock()
	defer c.mgr.admission.unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.polling = true
	c.polled = c.advertised
	return c.polled
}

// endPoll records that the outstanding long poll returned without a
// message: its commitment ends.
func (c *Controller) endPoll() {
	c.mgr.admission.lock()
	defer c.mgr.admission.unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.polling {
		c.lastPolled = c.polled
	}
	c.polling = false
	c.polls++
}

// pollDelivered records that the long poll returned a message. Its capacity
// stays committed until the event loop processed the message (whose
// statistics then account the jobs GitHub assigned against it); until then
// another scale set's pass must not reuse that capacity.
func (c *Controller) pollDelivered() {
	c.mgr.admission.lock()
	defer c.mgr.admission.unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.polling {
		c.lastPolled = c.polled
		c.delivering = true
	}
	c.polls++
}

// messageProcessedLocked ends the commitment of a delivered poll. Callers
// hold the admission coordinator and c.mu.
func (c *Controller) messageProcessedLocked() {
	if c.delivering {
		c.delivering = false
		c.polling = false
	}
}

// pollState returns the outstanding poll (if any), its capacity, and the
// number of polls completed.
func (c *Controller) pollState() (bool, int, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.polling, c.polled, c.polls
}

func (c *Controller) setResolveError(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resolveError = ""
	if err != nil {
		c.resolveError = c.registry.RedactError(err).Error()
	}
}

func (c *Controller) setAdvertiser(a interface{ SetMaxRunners(int) }) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.advertiser = a
	if a != nil {
		a.SetMaxRunners(c.advertised)
	}
}

// setAdvertised records the capacity this scale set's session advertises
// (outside a scheduling pass; see setAdvertisedLocked).
func (c *Controller) setAdvertised(n int) {
	c.mgr.admission.lock()
	defer c.mgr.admission.unlock()
	c.setAdvertisedLocked(n)
}

// setAdvertisedLocked records the capacity this scale set's session
// advertises and applies it to the running listener (listener.SetMaxRunners
// is a lock-free atomic store, safe while the listener runs; it is only
// informational, observedSession sends the recorded value). The caller
// holds the admission coordinator.
func (c *Controller) setAdvertisedLocked(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.advertised = n
	if c.advertiser != nil {
		c.advertiser.SetMaxRunners(n)
	}
}

// Advertised returns the capacity the scale set currently advertises.
func (c *Controller) Advertised() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.advertised
}
