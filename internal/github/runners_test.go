package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
)

const (
	repoScope = "/repos/acme/app"
	keyStatus = "status"
	keyBusy   = "busy"
	keyName   = "name"
	runnerA   = "runner-a"
	online    = "online"
)

func TestAPIBaseURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/o/r":          "https://api.github.com",
		"https://acme.ghe.com/o/r":        "https://api.acme.ghe.com",
		"https://ghes.example.com/o/r":    "https://ghes.example.com/api/v3",
		"https://GHES.example.com:8443/o": "https://ghes.example.com:8443/api/v3",
	} {
		u, _ := url.Parse(in)
		if got := apiBaseURL(u); got != want {
			t.Errorf("apiBaseURL(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestNewRESTRunnersScope(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/acme/app": repoScope,
		"https://github.com/acme":     "/orgs/acme",
	} {
		r, err := newRESTRunners(in, staticToken("t"), http.DefaultClient)
		if err != nil || r.scope != want {
			t.Errorf("scope(%s) = %q, %v; want %q", in, r.scope, err, want)
		}
	}
	if _, err := newRESTRunners("https://github.com/enterprises/e", staticToken("t"), http.DefaultClient); err == nil {
		t.Error("enterprise URLs must be rejected")
	}
}

// runnersServer serves GET .../actions/runners with the given runners and
// records the request.
func runnersServer(t *testing.T, status int, runners []map[string]any, gotQuery *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != repoScope+"/actions/runners" || r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if gotQuery != nil {
			*gotQuery = r.URL.Query().Get("name")
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(runners), "runners": runners})
	}))
}

func TestRunnerStatusMapping(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		runners []map[string]any
		want    RunnerStatus
	}{
		{"absent", nil, RunnerStatus{}},
		{"offline identity (JIT created, not connected)", []map[string]any{{"id": 26, keyName: runnerA, keyStatus: "offline", keyBusy: false}},
			RunnerStatus{Exists: true, ID: 26}},
		{"online idle", []map[string]any{{"id": 26, keyName: runnerA, keyStatus: online, keyBusy: false}},
			RunnerStatus{Exists: true, ID: 26, Online: true}},
		{"online busy", []map[string]any{{"id": 26, keyName: runnerA, keyStatus: online, keyBusy: true}},
			RunnerStatus{Exists: true, ID: 26, Online: true, Busy: true}},
		{"only a prefix match is not the runner", []map[string]any{{"id": 3, keyName: "runner-a-2", keyStatus: online, keyBusy: false}},
			RunnerStatus{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var q string
			srv := runnersServer(t, http.StatusOK, tc.runners, &q)
			defer srv.Close()
			r := &restRunners{apiBase: srv.URL, scope: repoScope, tokens: staticToken("tok"), http: srv.Client()}
			got, err := r.status(ctx, runnerA)
			if err != nil || got != tc.want {
				t.Fatalf("status = %+v, %v; want %+v", got, err, tc.want)
			}
			if q != runnerA {
				t.Fatalf("name filter = %q", q)
			}
			if got.Ready() != (tc.want.Online && !tc.want.Busy) {
				t.Fatalf("Ready() = %v for %+v", got.Ready(), got)
			}
		})
	}
}

// TestRunnerStatusErrorIsNeverAbsent verifies that API failures surface as
// errors, never as an authoritative "absent" (which could trigger removal).
func TestRunnerStatusErrorIsNeverAbsent(t *testing.T) {
	for _, code := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError} {
		srv := runnersServer(t, code, nil, nil)
		r := &restRunners{apiBase: srv.URL, scope: repoScope, tokens: staticToken("tok"), http: srv.Client()}
		if _, err := r.status(context.Background(), runnerA); err == nil {
			t.Errorf("HTTP %d must be an error", code)
		}
		srv.Close()
	}
}

func testRSAKey(t *testing.T) (*rsa.PrivateKey, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

// TestAppInstallationTokens verifies the App JWT (RS256, issuer = client
// ID), caching until shortly before expiry, and redaction registration.
func TestAppInstallationTokens(t *testing.T) {
	key, pemKey := testRSAKey(t)
	var mints atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/app/installations/42/access_tokens" {
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		raw := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		tok, err := jwt.Parse(raw, func(*jwt.Token) (any, error) { return &key.PublicKey, nil },
			jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer("Iv23client"))
		if err != nil || !tok.Valid {
			http.Error(w, "bad jwt", http.StatusUnauthorized)
			return
		}
		n := mints.Add(1)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      fmt.Sprintf("ghs_installation_token_%d", n),
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	}))
	defer srv.Close()

	reg := security.NewSecretRegistry()
	a, err := newAppInstallationTokens(srv.URL, "Iv23client", 42, pemKey, srv.Client(), reg)
	if err != nil {
		t.Fatal(err)
	}
	first, err := a.token(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if second, _ := a.token(context.Background()); second != first || mints.Load() != 1 {
		t.Fatalf("token must be cached (mints=%d)", mints.Load())
	}
	if got := reg.Redact("token=" + first); strings.Contains(got, first) {
		t.Fatal("installation tokens must be registered for redaction")
	}
	// Within the refresh margin of expiry a new token is minted.
	a.now = func() time.Time { return time.Now().Add(time.Hour - tokenRefreshMargin + time.Second) }
	if third, _ := a.token(context.Background()); third == first || mints.Load() != 2 {
		t.Fatalf("token must be refreshed near expiry (mints=%d)", mints.Load())
	}
}

func TestAppInstallationTokensRejectsBadKeys(t *testing.T) {
	if _, err := newAppInstallationTokens("x", "c", 1, []byte("not pem"), http.DefaultClient, security.NewSecretRegistry()); err == nil {
		t.Error("non-PEM key must be rejected")
	}
}
