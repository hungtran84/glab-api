package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

type contextKey string

const subjectKey contextKey = "auth_subject"

// IdentityCookie is the HttpOnly cookie set by glab-web (Next.js middleware)
// after a successful Auth.js sign-in. It carries an HS256 JWT signed with the
// shared AUTH_SECRET.
const IdentityCookie = "glab_identity"

const (
	expectedIssuer   = "glab-web"
	expectedAudience = "glab-api"
	clockSkew        = 60 * time.Second
)

// Config controls authentication.
type Config struct {
	// Mode supports:
	//   "session"    (default) require a valid glab_identity cookie or Bearer token
	//   "dev-bypass" allow unauthenticated local testing as dev-user
	Mode string
	// Secret is the shared AUTH_SECRET used to verify HS256 identity tokens.
	Secret string
}

// SubjectFromContext extracts the authenticated user (email) set by Middleware.
func SubjectFromContext(ctx context.Context) (string, bool) {
	sub, ok := ctx.Value(subjectKey).(string)
	return sub, ok && sub != ""
}

type identityClaims struct {
	Iss   string          `json:"iss"`
	Aud   json.RawMessage `json:"aud"`
	Sub   string          `json:"sub"`
	Email string          `json:"email"`
	Exp   int64           `json:"exp"`
	Nbf   int64           `json:"nbf"`
}

func audienceMatches(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		return one == expectedAudience
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		for _, a := range many {
			if a == expectedAudience {
				return true
			}
		}
	}
	return false
}

// VerifyIdentityToken validates an HS256 JWT issued by glab-web and returns the user email.
func VerifyIdentityToken(token, secret string, now time.Time) (string, error) {
	if secret == "" {
		return "", errors.New("auth secret not configured")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("malformed token")
	}
	headerJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", errors.New("malformed header")
	}
	var hdr struct {
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(headerJSON, &hdr); err != nil || hdr.Alg != "HS256" {
		return "", errors.New("unsupported alg")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", errors.New("malformed signature")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return "", errors.New("bad signature")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", errors.New("malformed payload")
	}
	var c identityClaims
	if err := json.Unmarshal(payload, &c); err != nil {
		return "", errors.New("malformed claims")
	}
	if c.Iss != expectedIssuer || !audienceMatches(c.Aud) {
		return "", errors.New("wrong issuer or audience")
	}
	if c.Exp == 0 || now.After(time.Unix(c.Exp, 0).Add(clockSkew)) {
		return "", errors.New("token expired")
	}
	if c.Nbf != 0 && now.Add(clockSkew).Before(time.Unix(c.Nbf, 0)) {
		return "", errors.New("token not yet valid")
	}
	email := strings.ToLower(strings.TrimSpace(c.Email))
	if email == "" {
		return "", errors.New("missing email")
	}
	return email, nil
}

func tokenFromRequest(r *http.Request) string {
	if c, err := r.Cookie(IdentityCookie); err == nil && c.Value != "" {
		return c.Value
	}
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(header, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
	}
	return ""
}

// Middleware authenticates requests for lab endpoints and the terminal WebSocket.
func Middleware(cfg Config) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if cfg.Mode == "dev-bypass" {
				ctx := context.WithValue(r.Context(), subjectKey, "dev-user")
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			token := tokenFromRequest(r)
			if token == "" {
				writeUnauthorized(w, "sign-in required")
				return
			}
			email, err := VerifyIdentityToken(token, cfg.Secret, time.Now())
			if err != nil {
				writeUnauthorized(w, "invalid or expired session")
				return
			}
			ctx := context.WithValue(r.Context(), subjectKey, email)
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
