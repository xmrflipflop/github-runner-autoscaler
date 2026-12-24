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
	Live      bool            `json:"live"`
	Ready     bool            `json:"ready"`
	Details   map[string]bool `json:"details,omitempty"`
	Timestamp time.Time       `json:"timestamp"`
}

// Checker aggregates readiness conditions.
type Checker struct {
	mu       sync.RWMutex
	ready    bool
	details  map[string]bool
	server   *http.Server
	listener net.Listener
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

// SetReady marks the controller ready or not ready.
func (c *Checker) SetReady(ready bool) {
	c.mu.Lock()
	c.ready = ready
	c.mu.Unlock()
}

// SetDetail records a named readiness condition.
func (c *Checker) SetDetail(name string, ok bool) {
	c.mu.Lock()
	c.details[name] = ok
	c.mu.Unlock()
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
	writeStatus(w, Status{Live: true, Timestamp: time.Now().UTC()})
}

func (c *Checker) handleReady(w http.ResponseWriter, _ *http.Request) {
	c.mu.RLock()
	ready := c.ready
	details := make(map[string]bool, len(c.details))
	for k, v := range c.details {
		details[k] = v
	}
	c.mu.RUnlock()
	writeStatus(w, Status{Live: true, Ready: ready, Details: details, Timestamp: time.Now().UTC()})
}

func writeStatus(w http.ResponseWriter, s Status) {
	w.Header().Set("Content-Type", "application/json")
	if !s.Ready {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(s)
}
