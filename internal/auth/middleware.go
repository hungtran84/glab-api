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

const (
	subjectKey  contextKey = "auth_subject"
	identityKey contextKey = "auth_identity"
)

// IdentityCookie is the HttpOnly cookie set by glab-web (Next.js middleware)
// after a successful Auth.js sign-in. It carries an HS256 JWT signed with the
// shared AUTH_SECRET.
const IdentityCookie = "glab_identity"

const (
	expectedIssuer   = "glab-web"
	expectedAudience = "glab-api"
	clockSkew        = 60 * time.Second
)

// Identity carries the verified claims of a signed-in user.
type Identity struct {
	Email     string
	Name      string
	Provider  string
	AvatarURL string
	Sub       string
}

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

// IdentityFromContext extracts the authenticated Identity set by Middleware.
func IdentityFromContext(ctx context.Context) (Identity, bool) {
	if id, ok := ctx.Value(identityKey).(Identity); ok && id.Email != "" {
		return id, true
	}
	if sub, ok := SubjectFromContext(ctx); ok {
		return Identity{Email: sub}, true
	}
	return Identity{}, false
}

type identityClaims struct {
	Iss      string          `json:"iss"`
	Aud      json.RawMessage `json:"aud"`
	Sub      string          `json:"sub"`
	Email    string          `json:"email"`
	Name     string          `json:"name"`
	Provider string          `json:"provider"`
	Image    string          `json:"image"`
	Exp      int64           `json:"exp"`
	Nbf      int64           `json:"nbf"`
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

// VerifyIdentity validates an HS256 JWT issued by glab-web and returns the user Identity.
func VerifyIdentity(token, secret string, now time.Time) (Identity, error) {
	if secret == "" {
		return Identity{}, errors.New("auth secret not configured")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return Identity{}, errors.New("malformed token")
	}
	headerJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Identity{}, errors.New("malformed header")
	}
	var hdr struct {
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(headerJSON, &hdr); err != nil || hdr.Alg != "HS256" {
		return Identity{}, errors.New("unsupported alg")
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	expectedSig := mac.Sum(nil)
	gotSig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(gotSig, expectedSig) {
		return Identity{}, errors.New("invalid signature")
	}

	payloadJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Identity{}, errors.New("malformed payload")
	}
	var c identityClaims
	if err := json.Unmarshal(payloadJSON, &c); err != nil {
		return Identity{}, errors.New("invalid claims")
	}
	if c.Iss != expectedIssuer {
		return Identity{}, errors.New("invalid issuer")
	}
	if !audienceMatches(c.Aud) {
		return Identity{}, errors.New("invalid audience")
	}
	if c.Exp == 0 || now.Add(-clockSkew).After(time.Unix(c.Exp, 0)) {
		return Identity{}, errors.New("token expired")
	}
	if c.Nbf != 0 && now.Add(clockSkew).Before(time.Unix(c.Nbf, 0)) {
		return Identity{}, errors.New("token not yet valid")
	}
	email := strings.ToLower(strings.TrimSpace(c.Email))
	if email == "" {
		return Identity{}, errors.New("missing email")
	}
	provider := strings.ToLower(strings.TrimSpace(c.Provider))
	if provider == "" {
		provider = "google"
	}
	return Identity{
		Email:     email,
		Name:      strings.TrimSpace(c.Name),
		Provider:  provider,
		AvatarURL: strings.TrimSpace(c.Image),
		Sub:       strings.TrimSpace(c.Sub),
	}, nil
}

// VerifyIdentityToken validates an HS256 JWT issued by glab-web and returns the user email.
func VerifyIdentityToken(token, secret string, now time.Time) (string, error) {
	id, err := VerifyIdentity(token, secret, now)
	if err != nil {
		return "", err
	}
	return id.Email, nil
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
				id := Identity{Email: "dev-user", Name: "Dev User", Provider: "dev", Sub: "dev-user"}
				ctx := context.WithValue(r.Context(), subjectKey, id.Email)
				ctx = context.WithValue(ctx, identityKey, id)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			token := tokenFromRequest(r)
			if token == "" {
				writeUnauthorized(w, "sign-in required")
				return
			}
			id, err := VerifyIdentity(token, cfg.Secret, time.Now())
			if err != nil {
				writeUnauthorized(w, "invalid or expired session")
				return
			}
			ctx := context.WithValue(r.Context(), subjectKey, id.Email)
			ctx = context.WithValue(ctx, identityKey, id)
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
