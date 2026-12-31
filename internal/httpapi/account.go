package httpapi

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/hungtran84/glab-api/internal/account"
	"github.com/hungtran84/glab-api/internal/auth"
)

func registerAccountRoutes(mux *http.ServeMux, authMW func(http.Handler) http.Handler, store *account.Store, logger *slog.Logger) {
	mux.Handle("GET /api/v1/me", authMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := auth.IdentityFromContext(r.Context())
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized", "message": "sign-in required"})
			return
		}
		if store == nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"enabled": false,
				"user": map[string]any{
					"email":     id.Email,
					"name":      id.Name,
					"provider":  id.Provider,
					"avatarUrl": id.AvatarURL,
				},
			})
			return
		}
		u, err := store.EnsureUser(r.Context(), id)
		if err != nil {
			logger.Error("ensure user failed", "email", id.Email, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "account_error", "message": "failed to load user profile"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled": true,
			"user":    u,
		})
	})))

	mux.Handle("GET /api/v1/me/ledger", authMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if store == nil {
			writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "entries": []any{}})
			return
		}
		id, ok := auth.IdentityFromContext(r.Context())
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized", "message": "sign-in required"})
			return
		}
		u, err := store.EnsureUser(r.Context(), id)
		if err != nil {
			logger.Error("ensure user failed", "email", id.Email, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "account_error", "message": "failed to load ledger"})
			return
		}
		limit := parseLimit(r, 50)
		entries, err := store.ListLedger(r.Context(), u.ID, limit)
		if err != nil {
			logger.Error("list ledger failed", "userId", u.ID, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "ledger_error", "message": "failed to load credit history"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled": true,
			"balance": u.Balance,
			"entries": entries,
		})
	})))

	mux.Handle("GET /api/v1/me/labs", authMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if store == nil {
			writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "runs": []any{}})
			return
		}
		id, ok := auth.IdentityFromContext(r.Context())
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized", "message": "sign-in required"})
			return
		}
		u, err := store.EnsureUser(r.Context(), id)
		if err != nil {
			logger.Error("ensure user failed", "email", id.Email, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "account_error", "message": "failed to load lab history"})
			return
		}
		limit := parseLimit(r, 50)
		runs, err := store.ListLabRuns(r.Context(), u.ID, limit)
		if err != nil {
			logger.Error("list lab runs failed", "userId", u.ID, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "history_error", "message": "failed to load lab history"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled": true,
			"runs":    runs,
		})
	})))

	mux.Handle("POST /api/v1/admin/users/{id}/credits", authMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if store == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "credits_disabled", "message": "credits system is not enabled"})
			return
		}
		callerID, ok := auth.IdentityFromContext(r.Context())
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized", "message": "sign-in required"})
			return
		}
		caller, err := store.EnsureUser(r.Context(), callerID)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "account_error", "message": "failed to verify admin"})
			return
		}
		if caller.Role != "admin" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden", "message": "admin role required"})
			return
		}

		target := strings.TrimSpace(r.PathValue("id"))
		var req struct {
			Delta          int    `json:"delta"`
			Note           string `json:"note"`
			Reason         string `json:"reason"`
			IdempotencyKey string `json:"idempotencyKey"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Delta == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_request", "message": "non-zero delta is required"})
			return
		}
		note := req.Note
		if note == "" {
			note = req.Reason
		}
		entry, newBal, err := store.AdminAdjustCredits(r.Context(), target, req.Delta, note, req.IdempotencyKey)
		if err != nil {
			if errors.Is(err, account.ErrUserNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "target user not found"})
				return
			}
			logger.Error("admin adjust credits failed", "admin", caller.Email, "target", target, "delta", req.Delta, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "adjust_failed", "message": "failed to adjust credits"})
			return
		}
		logger.Info("admin adjusted credits", "admin", caller.Email, "target", target, "delta", req.Delta, "balance", newBal)
		writeJSON(w, http.StatusOK, map[string]any{
			"balance": newBal,
			"entry":   entry,
		})
	})))
}

func parseLimit(r *http.Request, def int) int {
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 200 {
			return n
		}
	}
	return def
}
