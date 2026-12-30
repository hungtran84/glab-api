package httpapi_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hungtran84/glab-api/internal/auth"
	"github.com/hungtran84/glab-api/internal/httpapi"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, nil))
}

func TestHealthz(t *testing.T) {
	mux := httpapi.NewMux(testLogger(), auth.Config{Mode: "oidc-stub"})
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if body["status"] != "ok" || body["service"] != "glab-api" {
		t.Fatalf("unexpected body: %+v", body)
	}
}

func TestListLabs(t *testing.T) {
	mux := httpapi.NewMux(testLogger(), auth.Config{Mode: "oidc-stub"})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/labs", nil)
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var body struct {
		Scenarios []httpapi.Scenario `json:"scenarios"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if len(body.Scenarios) == 0 {
		t.Fatalf("expected non-empty scenarios")
	}
}

func TestCreateLabRequiresAuth(t *testing.T) {
	mux := httpapi.NewMux(testLogger(), auth.Config{Mode: "oidc-stub"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/labs", bytes.NewBufferString(`{"scenarioId":"k8s-crashloop-debug"}`))
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
}

func TestCreateLabWithValidStubToken(t *testing.T) {
	mux := httpapi.NewMux(testLogger(), auth.Config{Mode: "oidc-stub"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/labs", bytes.NewBufferString(`{"scenarioId":"k8s-crashloop-debug"}`))
	req.Header.Set("Authorization", "Bearer header.payload.signature")
	rec := httptest.NewRecorder()

	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rec.Code, rec.Body.String())
	}
	var body httpapi.LabSessionStub
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if body.ScenarioID != "k8s-crashloop-debug" || body.Status != "Provisioning" {
		t.Fatalf("unexpected stub response: %+v", body)
	}
}
