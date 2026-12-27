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
		if err := m.do(ctx, func() error { return c.resolve(ctx, rs) }); err != nil {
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
	c.setSession(session)
	defer c.setSession(nil)

	l, err := listener.New(&observedSession{Client: session, ctrl: c}, listener.Config{
		ScaleSetID: c.ScaleSetID(),
		MaxRunners: c.Advertised(),
		Logger:     c.logger.With("component", "listener"),
	})
	if err != nil {
		return fmt.Errorf("failed to create listener: %w", err)
	}
	c.setAdvertiser(l)
	defer c.setAdvertiser(nil)
	err = l.Run(ctx, &scaler{c: c})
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
	s, err := c.sessions.MessageSession(ctx, c.ScaleSetID(), owner)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// scaler adapts a scale set's Controller to listener.Scaler: every message
// is processed by the shared event loop.
type scaler struct {
	c *Controller
}

func (s *scaler) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	return s.c.Scale(ctx, msg)
}

func (c *Controller) setSession(s listener.Client) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.session = s
	if s != nil {
		// A newly established session is healthy.
		c.sessionDown = false
		c.sessionOK = true
		c.sessionLastOK = time.Now()
		c.sessionError = ""
	}
}

func (c *Controller) markSessionDown(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessionDown = true
	c.sessionOK = false
	if err != nil {
		c.sessionError = c.registry.RedactError(err).Error()
	}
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
// and applies it to the running listener (listener.SetMaxRunners is safe to
// call while the listener runs; it takes effect on the next poll).
func (c *Controller) setAdvertised(n int) {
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
