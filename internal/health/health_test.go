package health

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestReadinessIsComputed verifies that /readyz is the AND of the startup
// gate and every recorded condition: a condition turning false (an unhealthy
// dependency or a stale reconciliation) drops readiness again, and readiness
// recovers when the condition is restored.
func TestReadinessIsComputed(t *testing.T) {
	c, err := NewChecker("")
	if err != nil {
		t.Fatal(err)
	}

	// Before the startup gate: not ready.
	if c.IsReady() {
		t.Fatal("must not be ready before the startup gate")
	}
	c.SetDetail("docker", true)
	c.SetDetail("reconciliation", true)
	if c.IsReady() {
		t.Fatal("conditions alone must not make the controller ready")
	}

	c.SetReady(true)
	if !c.IsReady() {
		t.Fatal("startup gate plus healthy conditions must be ready")
	}

	// A dependency becomes unhealthy: readiness must drop.
	c.SetDetail("docker", false)
	if c.IsReady() {
		t.Fatal("an unhealthy dependency must drop readiness")
	}
	// A stale reconciliation also drops readiness on its own.
	c.SetDetail("docker", true)
	c.SetDetail("reconciliation", false)
	if c.IsReady() {
		t.Fatal("a stale reconciliation must drop readiness")
	}
	// Recovery: all conditions healthy again.
	c.SetDetail("reconciliation", true)
	if !c.IsReady() {
		t.Fatal("readiness must recover when conditions recover")
	}
}

// TestReadyzEndpointStatus verifies the HTTP contract: 200 while ready,
// 503 with the failing condition visible in the details while not ready.
func TestReadyzEndpointStatus(t *testing.T) {
	c, err := NewChecker("")
	if err != nil {
		t.Fatal(err)
	}
	c.SetDetail("configuration", true)
	c.SetDetail("docker", true)

	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec := httptest.NewRecorder()
	c.handleReady(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 before the startup gate", rec.Code)
	}

	c.SetReady(true)
	rec = httptest.NewRecorder()
	c.handleReady(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 when ready", rec.Code)
	}
	var st Status
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Ready || !st.Details["docker"] || !st.Details["configuration"] {
		t.Fatalf("unexpected status payload: %+v", st)
	}

	c.SetDetail("docker", false)
	rec = httptest.NewRecorder()
	c.handleReady(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 when a dependency is unhealthy", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Details["docker"] {
		t.Fatal("the unhealthy condition must be visible in the details")
	}
}

// TestLiveIsIndependentOfReadiness verifies liveness stays true while the
// controller is not ready: a not-ready controller is still alive.
func TestLiveIsIndependentOfReadiness(t *testing.T) {
	c, err := NewChecker("")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	c.handleLive(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var st Status
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Live || st.Ready {
		t.Fatalf("unexpected status payload: %+v", st)
	}
}
