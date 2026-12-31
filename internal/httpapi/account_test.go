package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/hungtran84/glab-api/internal/account"
	"github.com/hungtran84/glab-api/internal/auth"
	"github.com/hungtran84/glab-api/internal/db"
	"github.com/hungtran84/glab-api/internal/httpapi"
	"github.com/hungtran84/glab-api/internal/k8s"
)

type failingCreateStore struct {
	*fakeStore
	createErr error
}

func (f *failingCreateStore) Create(ctx context.Context, user, scenarioID string) (*k8s.Session, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	return f.fakeStore.Create(ctx, user, scenarioID)
}

func TestAccountDisabledWhenDBNone(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := &fakeStore{sessions: map[string]*k8s.Session{}}
	mux := httpapi.NewMux(logger, auth.Config{Mode: "session", Secret: testSecret}, httpapi.Options{
		Store: store,
	})
	rec := do(mux, http.MethodGet, "/api/v1/me", "user@example.com", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /me status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Enabled bool `json:"enabled"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Enabled {
		t.Fatalf("expected enabled=false when Account store is nil")
	}
	// Starting a lab works without coins when disabled.
	rec = do(mux, http.MethodPost, "/api/v1/labs", "user@example.com", `{"scenarioId":"k8s-crashloop-debug"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /labs status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAccountEndpointsAndLabCredits(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, db.Config{Driver: "sqlite", URL: filepath.Join(t.TempDir(), "api.db")})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer d.Close()
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}

	acct := account.NewStore(d, account.Config{
		SignupBonus:    20,
		DefaultLabCost: 5,
		AdminEmails:    map[string]bool{"admin@example.com": true},
	})
	k8sStore := &failingCreateStore{fakeStore: &fakeStore{sessions: map[string]*k8s.Session{}}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mux := httpapi.NewMux(logger, auth.Config{Mode: "session", Secret: testSecret}, httpapi.Options{
		Store:          k8sStore,
		Account:        acct,
		DefaultLabCost: 5,
	})

	// 1. GET /api/v1/scenarios exposes cost.
	rec := do(mux, http.MethodGet, "/api/v1/scenarios", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /scenarios status=%d", rec.Code)
	}
	var scenResp struct {
		Scenarios []httpapi.Scenario `json:"scenarios"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &scenResp)
	if len(scenResp.Scenarios) == 0 || scenResp.Scenarios[0].Cost <= 0 {
		t.Fatalf("expected positive cost in scenarios: %+v", scenResp.Scenarios)
	}

	// 2. GET /api/v1/me grants 10-coin signup bonus.
	rec = do(mux, http.MethodGet, "/api/v1/me", "user@example.com", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /me status=%d body=%s", rec.Code, rec.Body.String())
	}
	var meResp struct {
		Enabled bool         `json:"enabled"`
		User    account.User `json:"user"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &meResp)
	if !meResp.Enabled || meResp.User.Balance != 20 {
		t.Fatalf("unexpected /me: %+v", meResp)
	}

	// 3. Start a 5-coin lab -> balance drops to 5.
	rec = do(mux, http.MethodPost, "/api/v1/labs", "user@example.com", `{"scenarioId":"k8s-crashloop-debug"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /labs status=%d body=%s", rec.Code, rec.Body.String())
	}
	var sess k8s.Session
	_ = json.Unmarshal(rec.Body.Bytes(), &sess)

	// 4. Delete lab (user stop) -> no refund, balance stays 5.
	rec = do(mux, http.MethodDelete, "/api/v1/labs/"+sess.SessionID, "user@example.com", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /labs status=%d", rec.Code)
	}
	u, _ := acct.GetUserByIDOrEmail(ctx, "user@example.com")
	if u.Balance != 10 {
		t.Fatalf("expected balance 10 after user stop, got %d", u.Balance)
	}

	// 5. Create failure -> refunded back to 5.
	k8sStore.createErr = errors.New("boom")
	rec = do(mux, http.MethodPost, "/api/v1/labs", "user@example.com", `{"scenarioId":"k8s-crashloop-debug"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on create error, got %d", rec.Code)
	}
	u, _ = acct.GetUserByIDOrEmail(ctx, "user@example.com")
	if u.Balance != 10 {
		t.Fatalf("expected balance 10 after create failure refund, got %d", u.Balance)
	}
	k8sStore.createErr = nil

	// 6. Spend remaining 5 -> balance 0 -> next start returns 402.
	rec = do(mux, http.MethodPost, "/api/v1/labs", "user@example.com", `{"scenarioId":"k8s-crashloop-debug"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", rec.Code)
	}
	var sess2 k8s.Session
	_ = json.Unmarshal(rec.Body.Bytes(), &sess2)

	rec = do(mux, http.MethodPost, "/api/v1/labs", "user@example.com", `{"scenarioId":"k8s-crashloop-debug"}`)
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 insufficient_balance, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 7. Mark sess2 Interrupted and GET it -> full refund back to 5.
	k8sStore.sessions[sess2.SessionID].Status = "Interrupted"
	rec = do(mux, http.MethodGet, "/api/v1/labs/"+sess2.SessionID, "user@example.com", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET interrupted lab status=%d", rec.Code)
	}
	u, _ = acct.GetUserByIDOrEmail(ctx, "user@example.com")
	if u.Balance != 10 {
		t.Fatalf("expected balance 10 after Interrupted refund, got %d", u.Balance)
	}

	// 8. Non-admin cannot adjust credits (403); admin can (200).
	rec = do(mux, http.MethodPost, "/api/v1/admin/users/user@example.com/credits", "user@example.com", `{"delta":25,"note":"test"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin, got %d", rec.Code)
	}
	rec = do(mux, http.MethodPost, "/api/v1/admin/users/user@example.com/credits", "admin@example.com", `{"delta":25,"note":"test","idempotencyKey":"k1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin, got %d body=%s", rec.Code, rec.Body.String())
	}
	u, _ = acct.GetUserByIDOrEmail(ctx, "user@example.com")
	if u.Balance != 35 {
		t.Fatalf("expected balance 35 after admin top-up, got %d", u.Balance)
	}
}
