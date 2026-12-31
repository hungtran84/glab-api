package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"k8s.io/client-go/tools/remotecommand"

	"github.com/hungtran84/glab-api/internal/auth"
	"github.com/hungtran84/glab-api/internal/httpapi"
	"github.com/hungtran84/glab-api/internal/k8s"
)

type fakeStore struct {
	sessions map[string]*k8s.Session
}

func (f *fakeStore) Create(_ context.Context, user, scenarioID string) (*k8s.Session, error) {
	s := &k8s.Session{
		SessionID:  fmt.Sprintf("lab-%08d", idCounter.Add(1)),
		ScenarioID: scenarioID,
		User:       user,
		Status:     "Provisioning",
		Namespace:  "lab-abc12345",
		TTLSeconds: 7200,
		CreatedAt:  time.Now().UTC(),
	}
	f.sessions[s.SessionID] = s
	return s, nil
}

func (f *fakeStore) Get(_ context.Context, id string) (*k8s.Session, error) {
	s, ok := f.sessions[id]
	if !ok {
		return nil, k8s.ErrNotFound
	}
	return s, nil
}

func (f *fakeStore) Delete(_ context.Context, id string) error {
	if _, ok := f.sessions[id]; !ok {
		return k8s.ErrNotFound
	}
	delete(f.sessions, id)
	return nil
}

func (f *fakeStore) List(_ context.Context) ([]k8s.Session, error) {
	out := make([]k8s.Session, 0, len(f.sessions))
	for _, s := range f.sessions {
		out = append(out, *s)
	}
	return out, nil
}

func (f *fakeStore) TouchActivity(_ context.Context, _ string) error { return nil }

func (f *fakeStore) CheckScenario(_ context.Context, id string) (*k8s.CheckResult, error) {
	s, ok := f.sessions[id]
	if !ok {
		return nil, k8s.ErrNotFound
	}
	return &k8s.CheckResult{
		SessionID:  s.SessionID,
		ScenarioID: s.ScenarioID,
		Passed:     true,
		Message:    "Passed!",
	}, nil
}

func (f *fakeStore) ExecShell(_ context.Context, _, _ string, _ io.Reader, _ io.Writer, _ remotecommand.TerminalSizeQueue) error {
	return nil
}

func (f *fakeStore) ExecTerminal(_ context.Context, _, _, _ string, _ []string, _ io.Reader, _ io.Writer, _ remotecommand.TerminalSizeQueue) error {
	return nil
}

func TestLabLifecycleEndpoints(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := &fakeStore{sessions: map[string]*k8s.Session{}}
	mux := httpapi.NewMux(logger, auth.Config{Mode: "dev-bypass"}, httpapi.Options{Store: store})

	// List scenarios
	req := httptest.NewRequest(http.MethodGet, "/api/v1/labs", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/labs = %d, want 200", rec.Code)
	}

	// Create session
	body := bytes.NewBufferString(`{"scenarioId":"k8s-crashloop-debug"}`)
	req = httptest.NewRequest(http.MethodPost, "/api/v1/labs", body)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /api/v1/labs = %d, want 202 (%s)", rec.Code, rec.Body.String())
	}
	var created k8s.Session
	if err := json.NewDecoder(rec.Body).Decode(&created); err != nil {
		t.Fatalf("decode created: %v", err)
	}

	// Get session
	req = httptest.NewRequest(http.MethodGet, "/api/v1/labs/"+created.SessionID, nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/labs/{id} = %d, want 200", rec.Code)
	}

	// Check scenario
	req = httptest.NewRequest(http.MethodPost, "/api/v1/labs/"+created.SessionID+"/check", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/labs/{id}/check = %d, want 200", rec.Code)
	}

	// Delete session
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/labs/"+created.SessionID, nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/v1/labs/{id} = %d, want 200", rec.Code)
	}
}
