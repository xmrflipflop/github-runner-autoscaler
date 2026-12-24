package security

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestRedactReplacesSecrets(t *testing.T) {
	r := NewSecretRegistry()
	r.Add("super-secret-token-value", "another-secret")

	got := r.Redact("error: super-secret-token-value and another-secret and ok")
	if strings.Contains(got, "super-secret-token-value") || strings.Contains(got, "another-secret") {
		t.Fatalf("secret not redacted: %s", got)
	}
	if !strings.Contains(got, Redacted) {
		t.Fatalf("placeholder missing: %s", got)
	}
	if !strings.Contains(got, "ok") {
		t.Fatalf("non-secret content corrupted: %s", got)
	}
}

func TestRedactSkipsShortValues(t *testing.T) {
	r := NewSecretRegistry()
	r.Add("ab") // too short, ignored
	if got := r.Redact("ab normal text"); got != "ab normal text" {
		t.Fatalf("short value should not be redacted: %q", got)
	}
}

func TestRedactErrorDetachesChain(t *testing.T) {
	r := NewSecretRegistry()
	r.Add("SECRET123456789")

	orig := &leakyError{msg: "failed with SECRET123456789"}
	redacted := r.RedactError(orig)
	if strings.Contains(redacted.Error(), "SECRET123456789") {
		t.Fatalf("secret present in redacted error: %s", redacted.Error())
	}
	// The redacted error must not wrap the original (which would leak via
	// errors.As/Unwrap chains).
	if errors.Is(redacted, orig) {
		t.Fatal("expected new error value")
	}
}

type leakyError struct{ msg string }

func (e *leakyError) Error() string { return e.msg }

func TestLoggerRedactsMessagesAndAttrs(t *testing.T) {
	r := NewSecretRegistry()
	r.Add("ghp_exampleTokenValue123456789")

	var buf bytes.Buffer
	logger := NewLogger(&buf, r, "json", slog.LevelDebug)
	logger.Info("job failed", "jit", "ACTIONS_RUNNER_INPUT_JITCONFIG=ghp_exampleTokenValue123456789", "runner", "runner-01")

	out := buf.String()
	if strings.Contains(out, "ghp_exampleTokenValue123456789") {
		t.Fatalf("secret leaked into log output: %s", out)
	}
	if !strings.Contains(out, Redacted) {
		t.Fatalf("no redaction placeholder in output: %s", out)
	}
	if !strings.Contains(out, "runner-01") {
		t.Fatalf("non-secret attr lost: %s", out)
	}

	// Verify JSON validity.
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("output is not valid JSON: %v", err)
	}
}

func TestHandlerWithAttrsAndGroup(t *testing.T) {
	r := NewSecretRegistry()
	r.Add("secret-value-abc")

	var buf bytes.Buffer
	logger := NewLogger(&buf, r, "text", slog.LevelDebug)
	child := logger.With("token", "secret-value-abc").WithGroup("ctx")
	child.Info("hello", "extra", "leaked secret-value-abc here")

	out := buf.String()
	if strings.Contains(out, "secret-value-abc") {
		t.Fatalf("secret leaked via WithAttrs/WithGroup: %s", out)
	}
}

func TestLevelParsing(t *testing.T) {
	cases := map[string]slog.Level{
		"debug": slog.LevelDebug,
		"INFO":  slog.LevelInfo,
		"warn":  slog.LevelWarn,
		"error": slog.LevelError,
		"bogus": slog.LevelInfo,
		"":      slog.LevelInfo,
	}
	for name, want := range cases {
		if got := Level(name); got != want {
			t.Errorf("Level(%q) = %v, want %v", name, got, want)
		}
	}
}
