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
)

// Redacted is the placeholder substituted for any secret value found in
// output.
const Redacted = "[REDACTED]"

// SecretRegistry tracks sensitive values so they can be scrubbed from log
// output and error strings before anything leaves the process.
type SecretRegistry struct {
	secrets []string
}

// NewSecretRegistry returns an empty registry.
func NewSecretRegistry() *SecretRegistry {
	return &SecretRegistry{}
}

// Add registers sensitive values. Empty or very short values are ignored to
// avoid corrupting ordinary output; real secrets (keys, tokens, JIT configs)
// are much longer. Values are stored only for the lifetime of the process.
func (r *SecretRegistry) Add(values ...string) {
	for _, v := range values {
		if len(v) < 4 {
			continue
		}
		r.secrets = append(r.secrets, v)
	}
}

// Redact replaces every registered secret appearing in s with the redaction
// placeholder.
func (r *SecretRegistry) Redact(s string) string {
	for _, secret := range r.secrets {
		if strings.Contains(s, secret) {
			s = strings.ReplaceAll(s, secret, Redacted)
		}
	}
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
	}
	return a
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
