package httpapi_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hungtran84/glab-api/internal/auth"
	"github.com/hungtran84/glab-api/internal/httpapi"
	"github.com/hungtran84/glab-api/internal/k8s"
)

const testSecret = "test-secret-0123456789"

var idCounter atomic.Int32

func (f *fakeStore) createUnique(user, scenarioID string) *k8s.Session {
	s := &k8s.Session{
		SessionID:  fmt.Sprintf("lab-%08d", idCounter.Add(1)),
		ScenarioID: scenarioID,
		User:       user,
		Status:     "Provisioning",
		TTLSeconds: 7200,
		CreatedAt:  time.Now().UTC(),
	}
	f.sessions[s.SessionID] = s
	return s
}

func mintToken(t *testing.T, email string, exp time.Time, secret string) string {
	t.Helper()
	enc := base64.RawURLEncoding
	h := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	p, _ := json.Marshal(map[string]any{"iss": "glab-web", "aud": "glab-api", "email": email, "exp": exp.Unix()})
	input := h + "." + enc.EncodeToString(p)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(input))
	return input + "." + enc.EncodeToString(mac.Sum(nil))
}

func do(mux http.Handler, method, path, email, body string) *httptest.ResponseRecorder {
	var rdr io.Reader
	if body != "" {
		rdr = bytes.NewBufferString(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	if email != "" {
		req.AddCookie(&http.Cookie{Name: auth.IdentityCookie, Value: mintTokenNoT(email)})
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func mintTokenNoT(email string) string {
	enc := base64.RawURLEncoding
	h := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	p, _ := json.Marshal(map[string]any{"iss": "glab-web", "aud": "glab-api", "email": email, "exp": time.Now().Add(time.Hour).Unix()})
	input := h + "." + enc.EncodeToString(p)
	mac := hmac.New(sha256.New, []byte(testSecret))
	mac.Write([]byte(input))
	return input + "." + enc.EncodeToString(mac.Sum(nil))
}

func TestSessionAuthAndCapacity(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := &fakeStore{sessions: map[string]*k8s.Session{}}
	mux := httpapi.NewMux(logger, auth.Config{Mode: "session", Secret: testSecret}, httpapi.Options{
		Store: store, MaxActiveLabs: 2, MaxActiveLabsPerUser: 1,
	})

	if rec := do(mux, http.MethodGet, "/healthz", "", ""); rec.Code != 200 {
		t.Fatalf("healthz = %d", rec.Code)
	}
	for _, tc := range []struct{ m, p string }{
		{http.MethodPost, "/api/v1/labs"},
		{http.MethodGet, "/api/v1/labs/lab-x"},
		{http.MethodDelete, "/api/v1/labs/lab-x"},
		{http.MethodPost, "/api/v1/labs/lab-x/check"},
		{http.MethodGet, "/ws/labs/lab-x"},
	} {
		if rec := do(mux, tc.m, tc.p, "", `{"scenarioId":"k8s-crashloop-debug"}`); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s unauthenticated = %d, want 401", tc.m, tc.p, rec.Code)
		}
	}

	// bad signature
	req := httptest.NewRequest(http.MethodPost, "/api/v1/labs", bytes.NewBufferString(`{"scenarioId":"k8s-crashloop-debug"}`))
	req.AddCookie(&http.Cookie{Name: auth.IdentityCookie, Value: mintToken(t, "a@example.com", time.Now().Add(time.Hour), "wrong")})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature = %d, want 401", rec.Code)
	}

	// user a creates
	rec = do(mux, http.MethodPost, "/api/v1/labs", "a@example.com", `{"scenarioId":"k8s-crashloop-debug"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("a create = %d %s", rec.Code, rec.Body.String())
	}
	var a k8s.Session
	_ = json.NewDecoder(rec.Body).Decode(&a)
	if a.User != "a@example.com" {
		t.Fatalf("session user = %q", a.User)
	}

	// user a second lab -> 429 per user
	rec = do(mux, http.MethodPost, "/api/v1/labs", "a@example.com", `{"scenarioId":"k8s-crashloop-debug"}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("a second = %d, want 429", rec.Code)
	}

	// user b creates (2 total)
	rec = do(mux, http.MethodPost, "/api/v1/labs", "b@example.com", `{"scenarioId":"k8s-crashloop-debug"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("b create = %d %s", rec.Code, rec.Body.String())
	}

	// user c -> 429 total cap
	rec = do(mux, http.MethodPost, "/api/v1/labs", "c@example.com", `{"scenarioId":"k8s-crashloop-debug"}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("c create = %d, want 429", rec.Code)
	}
	var body map[string]string
	_ = json.NewDecoder(rec.Body).Decode(&body)
	if body["message"] != "Hết chỗ, thử lại sau" {
		t.Fatalf("429 message = %q", body["message"])
	}

	// user b cannot read a's session
	if rec := do(mux, http.MethodGet, "/api/v1/labs/"+a.SessionID, "b@example.com", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("b reads a = %d, want 404", rec.Code)
	}
	if rec := do(mux, http.MethodGet, "/api/v1/labs/"+a.SessionID, "a@example.com", ""); rec.Code != http.StatusOK {
		t.Fatalf("a reads a = %d, want 200", rec.Code)
	}
	_ = context.Background()
}
