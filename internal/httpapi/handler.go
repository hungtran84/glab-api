package httpapi

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/hungtran84/glab-api/internal/auth"
)

// Scenario describes a lab exercise available in the catalog.
type Scenario struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Difficulty string `json:"difficulty"`
	TTLSeconds int    `json:"ttlSeconds"`
	Runtime    string `json:"runtime"`
}

// CreateLabRequest is the payload for POST /api/v1/labs.
type CreateLabRequest struct {
	ScenarioID string `json:"scenarioId"`
}

// LabSessionStub is the placeholder response until the LabSession CRD operator is wired.
type LabSessionStub struct {
	SessionID  string    `json:"sessionId"`
	ScenarioID string    `json:"scenarioId"`
	User       string    `json:"user"`
	Status     string    `json:"status"`
	TTLSeconds int       `json:"ttlSeconds"`
	CreatedAt  time.Time `json:"createdAt"`
}

var defaultScenarios = []Scenario{
	{
		ID:         "k8s-crashloop-debug",
		Title:      "Debug a CrashLoopBackOff Pod",
		Difficulty: "beginner",
		TTLSeconds: 7200,
		Runtime:    "vcluster",
	},
	{
		ID:         "k8s-netpol-isolate",
		Title:      "Restrict Pod Egress with NetworkPolicy",
		Difficulty: "intermediate",
		TTLSeconds: 7200,
		Runtime:    "vcluster",
	},
}

// NewMux wires all HTTP routes for glab-api.
func NewMux(logger *slog.Logger, authCfg auth.Config) http.Handler {
	mux := http.NewServeMux()
	authMW := auth.Middleware(authCfg)

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{
			"status":  "ok",
			"service": "glab-api",
		})
	})

	mux.HandleFunc("GET /api/v1/labs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"scenarios": defaultScenarios,
		})
	})

	createHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req CreateLabRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ScenarioID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":   "bad_request",
				"message": "scenarioId is required",
			})
			return
		}

		sub, _ := auth.SubjectFromContext(r.Context())
		logger.Info("lab session requested (stub)",
			"scenarioId", req.ScenarioID,
			"user", sub,
		)

		writeJSON(w, http.StatusAccepted, LabSessionStub{
			SessionID:  "lab-stub-001",
			ScenarioID: req.ScenarioID,
			User:       sub,
			Status:     "Provisioning",
			TTLSeconds: 7200,
			CreatedAt:  time.Now().UTC(),
		})
	})

	mux.Handle("POST /api/v1/labs", authMW(createHandler))

	return loggingMiddleware(logger, mux)
}

func loggingMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		logger.Info("http request",
			"method", r.Method,
			"path", r.URL.Path,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
