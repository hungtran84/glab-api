package httpapi_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/hungtran84/glab-api/internal/auth"
	"github.com/hungtran84/glab-api/internal/httpapi"
)

// fakeSiteverify mimics Cloudflare Siteverify for the documented test secrets
// and records the form it received.
type fakeSiteverify struct {
	mu     sync.Mutex
	calls  int
	last   url.Values
	status int
	reply  map[string]any
}

func (f *fakeSiteverify) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		f.calls++
		f.last = r.PostForm
		f.mu.Unlock()
		if f.status != 0 && f.status != http.StatusOK {
			w.WriteHeader(f.status)
			return
		}
		secret := r.PostForm.Get("secret")
		token := r.PostForm.Get("response")
		var reply map[string]any
		switch {
		case f.reply != nil:
			reply = f.reply
		case secret == "1x0000000000000000000000000000000AA":
			reply = map[string]any{"success": true, "hostname": "lab1.hungtran.dev", "action": "start_lab"}
		case secret == "2x0000000000000000000000000000000AA":
			reply = map[string]any{"success": false, "error-codes": []string{"invalid-input-response"}}
		case token == "good-token":
			reply = map[string]any{"success": true, "hostname": "lab1.hungtran.dev", "action": "start_lab"}
		default:
			reply = map[string]any{"success": false, "error-codes": []string{"invalid-input-response"}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(reply)
	}
}

func turnstileMux(cfg httpapi.TurnstileConfig) http.Handler {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return httpapi.NewMux(logger, auth.Config{Mode: "dev-bypass"}, httpapi.Options{Turnstile: cfg})
}

func post(mux http.Handler, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/labs", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestTurnstileDisabledIgnoresToken(t *testing.T) {
	mux := turnstileMux(httpapi.TurnstileConfig{Enabled: false})
	if rec := post(mux, `{"scenarioId":"k8s-crashloop-debug"}`, nil); rec.Code != http.StatusAccepted {
		t.Fatalf("disabled: got %d %s, want 202", rec.Code, rec.Body.String())
	}
}

func TestTurnstileEnabled(t *testing.T) {
	fake := &fakeSiteverify{}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	base := httpapi.TurnstileConfig{
		Enabled: true, Secret: "real-secret", Hostnames: []string{"lab1.hungtran.dev"},
		Action: httpapi.TurnstileAction, VerifyURL: srv.URL,
	}

	cases := []struct {
		name    string
		cfg     func(c httpapi.TurnstileConfig) httpapi.TurnstileConfig
		body    string
		headers map[string]string
		want    int
	}{
		{"missing token", nil, `{"scenarioId":"k8s-crashloop-debug"}`, nil, http.StatusForbidden},
		{"invalid token", nil, `{"scenarioId":"k8s-crashloop-debug","turnstileToken":"bad"}`, nil, http.StatusForbidden},
		{"valid token", nil, `{"scenarioId":"k8s-crashloop-debug","turnstileToken":"good-token"}`, map[string]string{"CF-Connecting-IP": "203.0.113.7"}, http.StatusAccepted},
		{"always passes test secret", func(c httpapi.TurnstileConfig) httpapi.TurnstileConfig {
			c.Secret = "1x0000000000000000000000000000000AA"
			return c
		}, `{"scenarioId":"k8s-crashloop-debug","turnstileToken":"XXXX.DUMMY.TOKEN.XXXX"}`, nil, http.StatusAccepted},
		{"always fails test secret", func(c httpapi.TurnstileConfig) httpapi.TurnstileConfig {
			c.Secret = "2x0000000000000000000000000000000AA"
			return c
		}, `{"scenarioId":"k8s-crashloop-debug","turnstileToken":"good-token"}`, nil, http.StatusForbidden},
		{"missing secret fails closed", func(c httpapi.TurnstileConfig) httpapi.TurnstileConfig {
			c.Secret = ""
			return c
		}, `{"scenarioId":"k8s-crashloop-debug","turnstileToken":"good-token"}`, nil, http.StatusForbidden},
		{"missing hostnames fails closed", func(c httpapi.TurnstileConfig) httpapi.TurnstileConfig {
			c.Hostnames = nil
			return c
		}, `{"scenarioId":"k8s-crashloop-debug","turnstileToken":"good-token"}`, nil, http.StatusForbidden},
		{"wrong hostname", func(c httpapi.TurnstileConfig) httpapi.TurnstileConfig {
			c.Hostnames = []string{"other.example.com"}
			return c
		}, `{"scenarioId":"k8s-crashloop-debug","turnstileToken":"good-token"}`, nil, http.StatusForbidden},
		{"wrong action", func(c httpapi.TurnstileConfig) httpapi.TurnstileConfig {
			c.Action = "login"
			return c
		}, `{"scenarioId":"k8s-crashloop-debug","turnstileToken":"good-token"}`, nil, http.StatusForbidden},
	}
	for _, tc := range cases {
		cfg := base
		if tc.cfg != nil {
			cfg = tc.cfg(base)
		}
		rec := post(turnstileMux(cfg), tc.body, tc.headers)
		if rec.Code != tc.want {
			t.Errorf("%s: got %d %s, want %d", tc.name, rec.Code, rec.Body.String(), tc.want)
		}
		if tc.want == http.StatusForbidden {
			var body map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if body["error"] != "turnstile_failed" || body["message"] == "" {
				t.Errorf("%s: unexpected 403 body %s", tc.name, rec.Body.String())
			}
		}
	}

	// remoteip comes from CF-Connecting-IP.
	_ = post(turnstileMux(base), `{"scenarioId":"k8s-crashloop-debug","turnstileToken":"good-token"}`, map[string]string{"CF-Connecting-IP": "203.0.113.7"})
	if got := fake.last.Get("remoteip"); got != "203.0.113.7" {
		t.Errorf("remoteip = %q, want 203.0.113.7", got)
	}
	if got := fake.last.Get("response"); got != "good-token" {
		t.Errorf("response = %q", got)
	}

	// Siteverify server error fails closed.
	bad := &fakeSiteverify{status: http.StatusInternalServerError}
	badSrv := httptest.NewServer(bad.handler())
	defer badSrv.Close()
	cfg := base
	cfg.VerifyURL = badSrv.URL
	if rec := post(turnstileMux(cfg), `{"scenarioId":"k8s-crashloop-debug","turnstileToken":"good-token"}`, nil); rec.Code != http.StatusForbidden {
		t.Errorf("siteverify 500: got %d, want 403", rec.Code)
	}

	// Unreachable Siteverify fails closed.
	cfg.VerifyURL = "http://127.0.0.1:1"
	if rec := post(turnstileMux(cfg), `{"scenarioId":"k8s-crashloop-debug","turnstileToken":"good-token"}`, nil); rec.Code != http.StatusForbidden {
		t.Errorf("siteverify unreachable: got %d, want 403", rec.Code)
	}
}

// A verified token still goes through the normal validation afterwards.
func TestTurnstilePassesBodyThrough(t *testing.T) {
	fake := &fakeSiteverify{}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	mux := turnstileMux(httpapi.TurnstileConfig{Enabled: true, Secret: "s", Hostnames: []string{"lab1.hungtran.dev"}, Action: "start_lab", VerifyURL: srv.URL})
	if rec := post(mux, `{"scenarioId":"does-not-exist","turnstileToken":"good-token"}`, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown scenario after verification: got %d, want 400", rec.Code)
	}
}
