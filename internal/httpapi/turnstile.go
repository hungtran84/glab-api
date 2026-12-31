package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// SiteverifyURL is the Cloudflare Turnstile verification endpoint.
const SiteverifyURL = "https://challenges.cloudflare.com/turnstile/v0/siteverify"

// TurnstileAction is the action the web widget sets on the Start Lab flow.
const TurnstileAction = "start_lab"

// TurnstileConfig configures bot protection for lab creation.
// When Enabled is false, no verification happens and behaviour is unchanged.
// When Enabled is true, verification fails closed: a missing secret, a missing
// token, a Siteverify error or a mismatch all reject the request.
type TurnstileConfig struct {
	Enabled bool
	Secret  string
	// Hostnames is the allowlist of frontend hostnames accepted from Siteverify.
	Hostnames []string
	// Action is the expected widget action. Empty disables the action check.
	Action string
	// VerifyURL overrides SiteverifyURL (tests only).
	VerifyURL string
	Client    *http.Client
}

type turnstileVerifier struct {
	cfg       TurnstileConfig
	hostnames map[string]bool
	client    *http.Client
	url       string
}

func newTurnstileVerifier(cfg TurnstileConfig) *turnstileVerifier {
	v := &turnstileVerifier{cfg: cfg, hostnames: map[string]bool{}, client: cfg.Client, url: cfg.VerifyURL}
	for _, h := range cfg.Hostnames {
		h = strings.ToLower(strings.TrimSpace(h))
		if h != "" {
			v.hostnames[h] = true
		}
	}
	if v.client == nil {
		v.client = &http.Client{Timeout: 10 * time.Second}
	}
	if v.url == "" {
		v.url = SiteverifyURL
	}
	return v
}

type siteverifyResponse struct {
	Success    bool     `json:"success"`
	Action     string   `json:"action"`
	Hostname   string   `json:"hostname"`
	ErrorCodes []string `json:"error-codes"`
}

var errTurnstileRejected = errors.New("turnstile verification failed")

// verify checks a Turnstile token with Siteverify. It returns nil only when
// Siteverify reports success, the action matches and the hostname is allowed.
func (v *turnstileVerifier) verify(ctx context.Context, token, remoteIP string) error {
	if strings.TrimSpace(v.cfg.Secret) == "" || len(v.hostnames) == 0 {
		return errors.New("turnstile is enabled but not configured")
	}
	if token == "" || len(token) > 2048 {
		return errTurnstileRejected
	}
	form := url.Values{}
	form.Set("secret", v.cfg.Secret)
	form.Set("response", token)
	if remoteIP != "" {
		form.Set("remoteip", remoteIP)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.url, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := v.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("siteverify returned non-200 status")
	}
	var out siteverifyResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return err
	}
	if !out.Success {
		return errTurnstileRejected
	}
	if v.cfg.Action != "" && out.Action != v.cfg.Action {
		return errTurnstileRejected
	}
	if !v.hostnames[strings.ToLower(out.Hostname)] {
		return errTurnstileRejected
	}
	return nil
}

// clientIP returns the visitor IP as seen by Cloudflare, falling back to the
// first X-Forwarded-For entry and then the connection address.
func clientIP(r *http.Request) string {
	if ip := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); ip != "" {
		return ip
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
