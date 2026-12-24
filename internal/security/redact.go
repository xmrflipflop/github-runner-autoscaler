// Package security provides secret redaction helpers used to keep sensitive
// values (GitHub App keys, PATs, JIT runner configurations, Docker TLS
// material) out of logs, errors and diagnostic output.
package security

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Redacted is the placeholder substituted for any secret value found in
// output.
const Redacted = "[REDACTED]"

// transientSecretTTL bounds how long volatile secrets (for example JIT
// runner configurations) are retained in the registry. Retaining them for
// the whole process lifetime would grow memory without bound and keep
// credentials in memory long after they are useless. Persistent secrets
// (private keys, PATs) never expire.
const transientSecretTTL = 2 * time.Hour

// secretEntry is one registered secret with an optional expiry.
type secretEntry struct {
	value   string
	expires time.Time // zero means never expires
}

// SecretRegistry tracks sensitive values so they can be scrubbed from log
// output and error strings before anything leaves the process. It is safe for
// concurrent use; transient secrets expire automatically.
type SecretRegistry struct {
	mu      sync.RWMutex
	secrets []secretEntry
	now     func() time.Time // injectable for tests; defaults to time.Now
}

// NewSecretRegistry returns an empty registry.
func NewSecretRegistry() *SecretRegistry {
	return &SecretRegistry{now: time.Now}
}

// Add registers sensitive values. Empty or very short values are ignored to
// avoid corrupting ordinary output; real secrets (keys, tokens, JIT configs)
// are much longer. Values are stored for the lifetime of the process.
func (r *SecretRegistry) Add(values ...string) {
	r.add(values, 0)
}

// AddTransient registers sensitive values that expire after the transient
// TTL. Use this for short-lived secrets such as JIT runner configurations so
// the registry does not accumulate credentials indefinitely.
func (r *SecretRegistry) AddTransient(values ...string) {
	r.add(values, transientSecretTTL)
}

func (r *SecretRegistry) add(values []string, ttl time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var expires time.Time
	if ttl > 0 {
		expires = r.currentTime().Add(ttl)
	}
	for _, v := range values {
		if len(v) < 4 {
			continue
		}
		r.secrets = append(r.secrets, secretEntry{value: v, expires: expires})
	}
}

func (r *SecretRegistry) currentTime() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// expiredLocked reports whether the entry has passed its expiry.
func (r *SecretRegistry) expiredLocked(e secretEntry) bool {
	return !e.expires.IsZero() && r.currentTime().After(e.expires)
}

// Redact replaces every registered secret appearing in s with the redaction
// placeholder. Expired transient secrets are dropped while redacting.
func (r *SecretRegistry) Redact(s string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	kept := r.secrets[:0]
	for _, e := range r.secrets {
		if r.expiredLocked(e) {
			continue
		}
		kept = append(kept, e)
		if strings.Contains(s, e.value) {
			s = strings.ReplaceAll(s, e.value, Redacted)
		}
	}
	r.secrets = kept
	return s
}

// RedactError returns an error whose message has all registered secrets
// removed. The returned error does not wrap the original, so the original
// error chain (which may carry the secret) cannot leak through it.
func (r *SecretRegistry) RedactError(err error) error {
	if err == nil {
		return nil
	}
	msg := r.Redact(err.Error())
	if msg == err.Error() {
		return err
	}
	return fmt.Errorf("%s", msg) //nolint:goerr113 // intentionally detached from the original chain to avoid leaks
}

// redactingHandler wraps a slog.Handler and redacts every message and
// attribute value before emitting.
type redactingHandler struct {
	inner    slog.Handler
	registry *SecretRegistry
}

// NewRedactingHandler returns a handler that emits records through inner with
// every message and attribute value scrubbed of registered secrets.
func NewRedactingHandler(inner slog.Handler, registry *SecretRegistry) slog.Handler {
	return &redactingHandler{inner: inner, registry: registry}
}

func (h *redactingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *redactingHandler) Handle(ctx context.Context, rec slog.Record) error {
	redacted := slog.NewRecord(rec.Time, rec.Level, h.registry.Redact(rec.Message), rec.PC)
	rec.Attrs(func(a slog.Attr) bool {
		redacted.AddAttrs(redactAttr(h.registry, a))
		return true
	})
	return h.inner.Handle(ctx, redacted)
}

func (h *redactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	redacted := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		redacted[i] = redactAttr(h.registry, a)
	}
	return &redactingHandler{inner: h.inner.WithAttrs(redacted), registry: h.registry}
}

func (h *redactingHandler) WithGroup(name string) slog.Handler {
	return &redactingHandler{inner: h.inner.WithGroup(name), registry: h.registry}
}

func redactAttr(registry *SecretRegistry, a slog.Attr) slog.Attr {
	switch a.Value.Kind() {
	case slog.KindString:
		a.Value = slog.StringValue(registry.Redact(a.Value.String()))
	case slog.KindLogValuer:
		v := a.Value.Resolve()
		if v.Kind() == slog.KindString {
			a.Value = slog.StringValue(registry.Redact(v.String()))
		}
	case slog.KindAny:
		// Structured attribute values (maps, slices, structs) are walked
		// recursively so secrets nested inside them are also redacted.
		a.Value = slog.AnyValue(redactValue(registry, a.Value.Any()))
	}
	return a
}

// redactValue recursively redacts registered secrets from structured values.
// Strings are redacted in place; maps and slices are walked element-wise.
// Other types are returned unchanged.
func redactValue(registry *SecretRegistry, v any) any {
	switch t := v.(type) {
	case string:
		return registry.Redact(t)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = redactValue(registry, val)
		}
		return out
	case map[any]any:
		out := make(map[any]any, len(t))
		for k, val := range t {
			out[k] = redactValue(registry, val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = redactValue(registry, val)
		}
		return out
	case []string:
		out := make([]string, len(t))
		for i, val := range t {
			out[i] = registry.Redact(val)
		}
		return out
	default:
		return v
	}
}

// Level parses a slog level name ("debug", "info", "warn", "error").
// Unrecognised values fall back to info.
func Level(name string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// NewLogger returns a slog.Logger writing to out that redacts registered
// secrets from all output. format is "json" or "text".
func NewLogger(out io.Writer, registry *SecretRegistry, format string, level slog.Level) *slog.Logger {
	var handler slog.Handler
	if strings.EqualFold(format, "json") {
		handler = slog.NewJSONHandler(out, &slog.HandlerOptions{Level: level})
	} else {
		handler = slog.NewTextHandler(out, &slog.HandlerOptions{Level: level})
	}
	return slog.New(NewRedactingHandler(handler, registry))
}
