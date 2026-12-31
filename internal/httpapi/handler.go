package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/hungtran84/glab-api/internal/account"
	"github.com/hungtran84/glab-api/internal/auth"
	"github.com/hungtran84/glab-api/internal/k8s"
	"github.com/hungtran84/glab-api/internal/telemetry"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"github.com/hungtran84/glab-api/scenarios"
)

// Scenario describes a lab exercise available in the catalog.
type Scenario struct {
	ID               string `json:"id" yaml:"id"`
	Title            string `json:"title" yaml:"title"`
	Exam             string `json:"exam" yaml:"exam"`
	Domain           string `json:"domain" yaml:"domain"`
	Difficulty       string `json:"difficulty" yaml:"difficulty"`
	EstimatedMinutes int    `json:"estimatedMinutes" yaml:"estimatedMinutes"`
	Nodes            int    `json:"nodes" yaml:"nodes"`
	TTLSeconds       int    `json:"ttlSeconds" yaml:"ttlSeconds"`
	Cost             int    `json:"cost" yaml:"cost"`
	Description      string `json:"description,omitempty" yaml:"description"`
	Instructions     string `json:"instructions,omitempty" yaml:"-"`
}

// CreateLabRequest is the payload for POST /api/v1/labs.
type CreateLabRequest struct {
	ScenarioID string `json:"scenarioId"`
	// TurnstileToken is the Cloudflare Turnstile token from the Start Lab flow.
	// Required only when Turnstile is enabled.
	TurnstileToken string `json:"turnstileToken,omitempty"`
}

// Options configures optional runtime dependencies for NewMux.
type Options struct {
	Store          k8s.SessionStore
	WebUpstreamURL string
	// MaxActiveLabs caps the total number of non-terminated LabSessions (0 = unlimited).
	MaxActiveLabs int
	// MaxActiveLabsPerUser caps active LabSessions per signed-in user (0 = unlimited).
	MaxActiveLabsPerUser int
	// Turnstile enables bot protection on POST /api/v1/labs.
	Turnstile TurnstileConfig
	// DatabaseDriver is reported by /healthz: none, sqlite or postgres.
	DatabaseDriver string
	// DatabasePing checks the database connection; nil when no database is configured.
	DatabasePing func(ctx context.Context) error
	// Account enables user profiles, credit ledger, and persistent lab history when non-nil.
	Account *account.Store
	// DefaultLabCost is used for scenarios without an explicit cost field (default 5).
	DefaultLabCost int
}

// TurnstileFailedMessage is returned with HTTP 403 when bot verification fails.
const TurnstileFailedMessage = "Bot verification failed. Please reload the page and try again."

// CapacityFullMessage is shown by the web UI when the demo capacity is reached.
const CapacityFullMessage = "Hết chỗ, thử lại sau"

func loadScenarios(defaultCost int) []Scenario {
	if defaultCost <= 0 {
		defaultCost = 5
	}
	result := make([]Scenario, 0, len(scenarios.Active.IDs))
	for _, id := range scenarios.Active.IDs {
		raw, err := scenarios.ReadFile(id + "/scenario.yaml")
		if err != nil {
			continue
		}
		var sc Scenario
		if err := yaml.Unmarshal(raw, &sc); err != nil {
			continue
		}
		if sc.Nodes <= 0 {
			sc.Nodes = 1
		}
		if sc.Cost <= 0 {
			sc.Cost = defaultCost
		}
		if md, err := scenarios.ReadFile(id + "/instructions.md"); err == nil {
			sc.Instructions = string(md)
		}
		result = append(result, sc)
	}
	return result
}

// NewMux wires all HTTP routes for glab-api (preserving backward compatibility).
func NewMux(logger *slog.Logger, authCfg auth.Config, opts ...Options) http.Handler {
	var opt Options
	if len(opts) > 0 {
		opt = opts[0]
	}

	defaultCost := opt.DefaultLabCost
	if defaultCost <= 0 && opt.Account != nil {
		defaultCost = opt.Account.DefaultLabCost()
	}
	catalog := loadScenarios(defaultCost)
	validScenarios := make(map[string]bool, len(catalog))
	for _, s := range catalog {
		validScenarios[s.ID] = true
	}

	mux := http.NewServeMux()
	authMW := auth.Middleware(authCfg)

	dbDriver := opt.DatabaseDriver
	if dbDriver == "" {
		dbDriver = "none"
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		// Liveness stays 200 even if the database is unreachable, so a database
		// outage does not restart the API; the body reports the database state.
		dbState := "disabled"
		if opt.DatabasePing != nil {
			if err := opt.DatabasePing(r.Context()); err != nil {
				dbState = "error"
			} else {
				dbState = "ok"
			}
		}
		writeJSON(w, http.StatusOK, map[string]string{
			"status":          "ok",
			"service":         "api",
			"scenarioSource":  scenarios.Active.Type,
			"scenarioVersion": scenarios.Active.Version,
			"dbDriver":        dbDriver,
			"dbStatus":        dbState,
		})
	})

	scenarioByID := make(map[string]Scenario, len(catalog))
	catalogSummary := make([]Scenario, 0, len(catalog))
	for _, s := range catalog {
		scenarioByID[s.ID] = s
		summary := s
		summary.Instructions = ""
		catalogSummary = append(catalogSummary, summary)
	}

	// Public catalog endpoints so visitors can browse labs before signing in.
	mux.HandleFunc("GET /api/v1/scenarios", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"scenarios": catalogSummary,
		})
	})
	mux.HandleFunc("GET /api/v1/scenarios/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		sc, ok := scenarioByID[id]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "scenario not found"})
			return
		}
		writeJSON(w, http.StatusOK, sc)
	})

	mux.Handle("GET /api/v1/labs", authMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"scenarios": catalog,
		})
	})))

	createHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req CreateLabRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ScenarioID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":   "bad_request",
				"message": "scenarioId is required",
			})
			return
		}
		if !validScenarios[req.ScenarioID] {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":   "invalid_scenario",
				"message": "unsupported scenarioId: " + req.ScenarioID,
			})
			return
		}

		sub, ok := auth.SubjectFromContext(r.Context())
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized", "message": "sign-in required"})
			return
		}

		if opt.Store != nil {
			// Serialize admission so concurrent requests cannot exceed the caps.
			admissionMu.Lock()
			defer admissionMu.Unlock()
			full, reason, err := capacityReached(r.Context(), opt, sub)
			if err != nil {
				logger.Error("list lab sessions failed", "err", err)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "list_failed", "message": "could not check lab capacity"})
				return
			}
			if full {
				telemetry.RecordLabStart(r.Context(), "limit_reached", req.ScenarioID)
				logger.InfoContext(r.Context(), "lab admission rejected: capacity", "user_id", telemetry.SafeUserID(sub), "scenario_id", req.ScenarioID, "reason", reason)
				w.Header().Set("Retry-After", "60")
				writeJSON(w, http.StatusTooManyRequests, map[string]string{
					"error":   "capacity_full",
					"reason":  reason,
					"message": CapacityFullMessage,
				})
				return
			}
		}

		if opt.Store == nil {
			logger.Info("lab session requested (stub mode)", "scenarioId", req.ScenarioID, "user", sub)
			writeJSON(w, http.StatusAccepted, k8s.Session{
				SessionID:  "lab-stub-001",
				ScenarioID: req.ScenarioID,
				User:       sub,
				Status:     "Provisioning",
				TTLSeconds: 7200,
				CreatedAt:  time.Now().UTC(),
			})
			return
		}

		if opt.Store != nil {
			if err := deleteInterruptedSessions(r.Context(), opt.Store, sub); err != nil {
				logger.Error("cleanup of interrupted lab sessions failed", "user", sub, "err", err)
			}
		}

		var activeRun *account.LabRun
		if opt.Account != nil {
			ident, _ := auth.IdentityFromContext(r.Context())
			sc := scenarioByID[req.ScenarioID]
			run, bal, err := opt.Account.StartLabRun(r.Context(), ident, sc.ID, sc.Cost)
			if err != nil {
				if errors.Is(err, account.ErrInsufficientBalance) {
					telemetry.RecordLabStart(r.Context(), "insufficient_credits", req.ScenarioID)
					logger.InfoContext(r.Context(), "lab admission rejected: insufficient coins", "user_id", telemetry.SafeUserID(sub), "scenario_id", req.ScenarioID, "balance", bal, "cost", sc.Cost)
					writeJSON(w, http.StatusPaymentRequired, map[string]any{
						"error":   "insufficient_balance",
						"balance": bal,
						"cost":    sc.Cost,
						"message": "You do not have enough coins to start this lab.",
					})
					return
				}
				telemetry.RecordLabStart(r.Context(), "error", req.ScenarioID)
				logger.ErrorContext(r.Context(), "start lab run failed", "scenario_id", req.ScenarioID, "user_id", telemetry.SafeUserID(sub), "err", err)
				writeJSON(w, http.StatusInternalServerError, map[string]string{
					"error":   "account_error",
					"message": "failed to process lab credits",
				})
				return
			}
			activeRun = run
			telemetry.RecordCoinsDebited(r.Context(), sc.Cost, sc.ID)
		}

		sess, err := opt.Store.Create(r.Context(), sub, req.ScenarioID)
		if err != nil {
			if activeRun != nil && opt.Account != nil {
				if rerr := opt.Account.FailStartAndRefund(r.Context(), activeRun.ID); rerr != nil {
					logger.Error("refund after create failure failed", "runId", activeRun.ID, "err", rerr)
				}
			}
			telemetry.RecordLabStart(r.Context(), "error", req.ScenarioID)
			logger.ErrorContext(r.Context(), "create lab session failed", "scenario_id", req.ScenarioID, "user_id", telemetry.SafeUserID(sub), "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{
				"error":   "create_failed",
				"message": "failed to create lab session",
			})
			return
		}
		if activeRun != nil && opt.Account != nil {
			if aerr := opt.Account.AttachSession(r.Context(), activeRun.ID, sess.SessionID); aerr != nil {
				logger.Error("attach session to lab run failed", "runId", activeRun.ID, "sessionId", sess.SessionID, "err", aerr)
			}
		}
		runID := ""
		uid := telemetry.SafeUserID(sub)
		if activeRun != nil {
			runID = activeRun.ID
			if activeRun.UserID != "" {
				uid = activeRun.UserID
			}
		}
		trace.SpanFromContext(r.Context()).SetAttributes(
			attribute.String("user_id", uid),
			attribute.String("lab_run_id", runID),
			attribute.String("labsession", sess.SessionID),
			attribute.String("scenario_id", sess.ScenarioID),
		)
		telemetry.RecordLabStart(r.Context(), "ok", sess.ScenarioID)
		logger.InfoContext(r.Context(), "lab session created",
			"labsession", sess.SessionID,
			"scenario_id", sess.ScenarioID,
			"user_id", uid,
			"lab_run_id", runID,
		)
		writeJSON(w, http.StatusAccepted, sess)
	})

	getHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if opt.Store == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "store unavailable"})
			return
		}
		sess, err := opt.Store.Get(r.Context(), id)
		if err != nil {
			if errors.Is(err, k8s.ErrNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "lab session not found"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "get_failed", "message": "failed to load lab session"})
			return
		}
		if !ownsSession(r, sess) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "lab session not found"})
			return
		}
		if opt.Account != nil {
			if serr := opt.Account.SyncSessionStatus(r.Context(), sess); serr != nil {
				logger.Warn("sync session status failed", "sessionId", sess.SessionID, "err", serr)
			}
		}
		writeJSON(w, http.StatusOK, sess)
	})

	deleteHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if opt.Store == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "store unavailable"})
			return
		}
		existing, err := opt.Store.Get(r.Context(), id)
		if err != nil || !ownsSession(r, existing) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "lab session not found"})
			return
		}
		if err := opt.Store.Delete(r.Context(), id); err != nil {
			if errors.Is(err, k8s.ErrNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "lab session not found"})
				return
			}
			logger.Error("delete lab failed", "sessionId", id, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "delete_failed", "message": "failed to end lab session"})
			return
		}
		if opt.Account != nil {
			if existing.Status == "Interrupted" || existing.Status == "Failed" {
				_ = opt.Account.SyncSessionStatus(r.Context(), existing)
			} else {
				_ = opt.Account.MarkUserStop(r.Context(), id)
			}
		}
		logger.Info("lab session deleted", "sessionId", id)
		writeJSON(w, http.StatusOK, map[string]any{
			"deleted":   true,
			"sessionId": id,
		})
	})

	checkHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if opt.Store == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable", "message": "store unavailable"})
			return
		}
		if existing, err := opt.Store.Get(r.Context(), id); err != nil || !ownsSession(r, existing) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "lab session not found"})
			return
		}
		res, err := opt.Store.CheckScenario(r.Context(), id)
		if err != nil {
			if errors.Is(err, k8s.ErrNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "lab session not found"})
				return
			}
			logger.Error("check lab failed", "sessionId", id, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "check_failed", "message": "failed to check lab solution"})
			return
		}
		if res.Passed && opt.Account != nil {
			_ = opt.Account.MarkCheckPassed(r.Context(), id)
		}
		writeJSON(w, http.StatusOK, res)
	})

	var createRoute http.Handler = createHandler
	if opt.Turnstile.Enabled {
		verifier := newTurnstileVerifier(opt.Turnstile)
		logger.Info("turnstile bot protection enabled for lab creation", "hostnames", opt.Turnstile.Hostnames, "action", opt.Turnstile.Action)
		createRoute = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Read the token here and restore the body for createHandler.
			var probe struct {
				TurnstileToken string `json:"turnstileToken"`
			}
			body, err := io.ReadAll(io.LimitReader(r.Body, 16<<10))
			if err == nil {
				_ = json.Unmarshal(body, &probe)
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			if err := verifier.verify(r.Context(), probe.TurnstileToken, clientIP(r)); err != nil {
				logger.Info("lab creation rejected: turnstile", "err", err)
				writeJSON(w, http.StatusForbidden, map[string]string{
					"error":   "turnstile_failed",
					"message": TurnstileFailedMessage,
				})
				return
			}
			createHandler(w, r)
		})
	}
	mux.Handle("POST /api/v1/labs", authMW(createRoute))
	mux.Handle("GET /api/v1/labs/{id}", authMW(getHandler))
	mux.Handle("DELETE /api/v1/labs/{id}", authMW(deleteHandler))
	mux.Handle("POST /api/v1/labs/{id}/check", authMW(checkHandler))
	registerAccountRoutes(mux, authMW, opt.Account, logger)

	// WebSocket terminal endpoints (same origin as FE and API).
	wsHandler := handleTerminalWS(logger, opt.Store)
	mux.Handle("GET /ws/labs/{id}", authMW(wsHandler))
	mux.Handle("GET /ws", authMW(wsHandler))

	// Optional reverse proxy for FE routes so a single tunnel origin serves /, /api/v1/*, and /ws/*.
	if opt.WebUpstreamURL != "" {
		if target, err := url.Parse(opt.WebUpstreamURL); err == nil {
			proxy := httputil.NewSingleHostReverseProxy(target)
			origDirector := proxy.Director
			proxy.Director = func(req *http.Request) {
				origHost := req.Host
				origProto := req.Header.Get("X-Forwarded-Proto")
				if origProto == "" {
					if req.TLS != nil {
						origProto = "https"
					} else {
						origProto = "http"
					}
				}
				origDirector(req)
				req.Host = target.Host
				if origHost != "" && req.Header.Get("X-Forwarded-Host") == "" {
					req.Header.Set("X-Forwarded-Host", origHost)
				}
				req.Header.Set("X-Forwarded-Proto", origProto)
			}
			mux.Handle("/", proxy)
		}
	}

	return otelhttp.NewHandler(loggingMiddleware(logger, mux), "glab-api")
}

func loggingMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if !strings.HasPrefix(r.URL.Path, "/_next/") {
			logger.InfoContext(r.Context(), "http request",
				"method", r.Method,
				"path", r.URL.Path,
				"duration_ms", time.Since(start).Milliseconds(),
			)
		}
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

var admissionMu sync.Mutex

// capacityReached counts existing LabSessions (a deleted session disappears, and a
// session being deleted still holds resources until it is gone, so both count as
// long as the object exists).
func capacityReached(ctx context.Context, opt Options, user string) (bool, string, error) {
	if opt.MaxActiveLabs <= 0 && opt.MaxActiveLabsPerUser <= 0 {
		return false, "", nil
	}
	sessions, err := opt.Store.List(ctx)
	if err != nil {
		return false, "", err
	}
	// Interrupted sessions no longer run an environment. They do not use
	// capacity, and the owner's next start removes them.
	active := make([]k8s.Session, 0, len(sessions))
	for _, s := range sessions {
		if s.Status == "Interrupted" {
			continue
		}
		active = append(active, s)
	}
	sessions = active
	if opt.MaxActiveLabs > 0 && len(sessions) >= opt.MaxActiveLabs {
		return true, "max_active_labs", nil
	}
	if opt.MaxActiveLabsPerUser > 0 {
		mine := 0
		for _, s := range sessions {
			if strings.EqualFold(s.User, user) {
				mine++
			}
		}
		if mine >= opt.MaxActiveLabsPerUser {
			return true, "max_active_labs_per_user", nil
		}
	}
	return false, "", nil
}

// ownsSession reports whether the authenticated user owns the session.
// In dev-bypass mode the subject is dev-user, matching sessions created in that mode.
func ownsSession(r *http.Request, sess *k8s.Session) bool {
	sub, ok := auth.SubjectFromContext(r.Context())
	if !ok || sess == nil {
		return false
	}
	return strings.EqualFold(sess.User, sub)
}

// deleteInterruptedSessions removes the user's sessions whose environment was
// lost, so starting the lab again works immediately.
func deleteInterruptedSessions(ctx context.Context, store k8s.SessionStore, user string) error {
	sessions, err := store.List(ctx)
	if err != nil {
		return err
	}
	for _, s := range sessions {
		if s.Status == "Interrupted" && strings.EqualFold(s.User, user) {
			if err := store.Delete(ctx, s.SessionID); err != nil && !errors.Is(err, k8s.ErrNotFound) {
				return err
			}
		}
	}
	return nil
}
