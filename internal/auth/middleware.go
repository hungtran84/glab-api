package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
)

type contextKey string

const subjectKey contextKey = "auth_subject"

// Config controls the OIDC/JWT authentication middleware stub.
type Config struct {
	// Mode supports "oidc-stub" (requires Bearer token with 3 JWT segments)
	// and "dev-bypass" (allows unauthenticated local testing as dev-user).
	Mode string
}

// SubjectFromContext extracts the authenticated subject set by Middleware.
func SubjectFromContext(ctx context.Context) (string, bool) {
	sub, ok := ctx.Value(subjectKey).(string)
	return sub, ok && sub != ""
}

// Middleware validates incoming Authorization headers.
// Replace the token check with full OIDC JWKS verification when wiring Google/GitHub SSO.
func Middleware(cfg Config) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if cfg.Mode == "dev-bypass" {
				ctx := context.WithValue(r.Context(), subjectKey, "dev-user")
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			header := strings.TrimSpace(r.Header.Get("Authorization"))
			if !strings.HasPrefix(header, "Bearer ") {
				writeUnauthorized(w, "missing bearer token")
				return
			}

			token := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
			parts := strings.Split(token, ".")
			if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
				writeUnauthorized(w, "malformed jwt token")
				return
			}

			ctx := context.WithValue(r.Context(), subjectKey, "oidc-stub-user")
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func writeUnauthorized(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error":   "unauthorized",
		"message": msg,
	})
}
