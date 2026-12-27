// Package health exposes liveness and readiness endpoints. The endpoints
// are bound to loopback by default and never publish secrets.
package health

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"sync"
	"time"
)

// Status reports the result of a health check.
type Status struct {
	Live  bool `json:"live"`
	Ready bool `json:"ready"`
	// Degraded reports that at least one scale set is unhealthy while the
	// controller as a whole is ready (healthy scale sets keep operating).
	Degraded  bool            `json:"degraded"`
	Details   map[string]bool `json:"details,omitempty"`
	ScaleSets map[string]any  `json:"scale_sets,omitempty"`
	Timestamp time.Time       `json:"timestamp"`
}

// Checker aggregates readiness conditions. Readiness is computed, not a
// one-way latch: every condition recorded through SetDetail must hold, and
// readiness drops as soon as any condition is updated to false (or a new
// condition is registered). SetReady remains the startup gate and is the
// only condition that is one-way within a run (the controller never becomes
// un-ready at startup once its sequence completed).
type Checker struct {
	mu        sync.RWMutex
	ready     bool
	degraded  bool
	scaleSets map[string]any
	details   map[string]bool
	server    *http.Server
	listener  net.Listener
}

// NewChecker creates a health checker. addr is the bind address, e.g.
// "127.0.0.1:8080". An empty addr disables the server (the controller can
// still run; health checks are then unavailable).
func NewChecker(addr string) (*Checker, error) {
	c := &Checker{details: map[string]bool{}}
	if addr == "" {
		return c, nil
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	c.listener = l
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", c.handleLive)
	mux.HandleFunc("/readyz", c.handleReady)
	c.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	return c, nil
}

// SetReady marks the controller ready or not ready. It is the startup gate.
func (c *Checker) SetReady(ready bool) {
	c.mu.Lock()
	c.ready = ready
	c.mu.Unlock()
}

// SetDetail records a named readiness condition. Readiness is the AND of the
// startup gate and every condition, so a condition turning false (an unhealthy
// dependency, a stale reconciliation) makes /readyz report 503 again.
func (c *Checker) SetDetail(name string, ok bool) {
	c.mu.Lock()
	c.details[name] = ok
	c.mu.Unlock()
}

// SetScaleSets records the per-scale-set health report and whether the
// controller is degraded (some scale set unhealthy). Per-scale-set health is
// informational: readiness is governed by the details (one of which reports
// whether any scale set is healthy), so one unavailable scale set does not
// make the whole controller unready.
func (c *Checker) SetScaleSets(scaleSets map[string]any, degraded bool) {
	c.mu.Lock()
	c.scaleSets = scaleSets
	c.degraded = degraded
	c.mu.Unlock()
}

// IsReady reports whether the startup gate holds and every recorded
// condition is true.
func (c *Checker) IsReady() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.ready {
		return false
	}
	for _, ok := range c.details {
		if !ok {
			return false
		}
	}
	return true
}

// Run serves health endpoints until ctx is done. It returns when the server
// shuts down or the listener fails.
func (c *Checker) Run(ctx context.Context) error {
	if c.server == nil {
		<-ctx.Done()
		return nil
	}
	errCh := make(chan error, 1)
	go func() {
		if err := c.server.Serve(c.listener); err != nil && err != http.ErrServerClosed {
			errCh <- err
			return
		}
		errCh <- nil
	}()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.server.Shutdown(shutdownCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

func (c *Checker) handleLive(w http.ResponseWriter, _ *http.Request) {
	writeStatus(w, Status{Live: true, Timestamp: time.Now().UTC()}, false)
}

func (c *Checker) handleReady(w http.ResponseWriter, _ *http.Request) {
	c.mu.RLock()
	ready := c.ready
	for _, ok := range c.details {
		if !ok {
			ready = false
			break
		}
	}
	details := make(map[string]bool, len(c.details))
	for k, v := range c.details {
		details[k] = v
	}
	scaleSets := c.scaleSets
	degraded := c.degraded
	c.mu.RUnlock()
	writeStatus(w, Status{Live: true, Ready: ready, Degraded: degraded, Details: details, ScaleSets: scaleSets, Timestamp: time.Now().UTC()}, true)
}

func writeStatus(w http.ResponseWriter, s Status, readyEndpoint bool) {
	w.Header().Set("Content-Type", "application/json")
	// Only the readiness endpoint reports 503 when not ready; liveness is
	// always 200 while the process is alive.
	if readyEndpoint && !s.Ready {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(s)
}
