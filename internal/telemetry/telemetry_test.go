package telemetry

import (
	"context"
	"strings"
	"testing"
)

func TestInitDisabledWhenUnset(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	p, err := Init(context.Background(), "glab-api", "test")
	if err != nil {
		t.Fatalf("Init returned error: %v", err)
	}
	if p.Enabled {
		t.Fatalf("expected Enabled=false when OTEL_EXPORTER_OTLP_ENDPOINT is unset")
	}
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown returned error: %v", err)
	}
}

func TestSafeUserIDHashesEmail(t *testing.T) {
	hashed := SafeUserID("Hung@Example.com")
	if !strings.HasPrefix(hashed, "u_") || strings.Contains(hashed, "@") {
		t.Fatalf("expected hashed user id without email, got %q", hashed)
	}
	if hashed != SafeUserID("hung@example.com") {
		t.Fatalf("expected deterministic hash")
	}
	if got := SafeUserID("usr-12345"); got != "usr-12345" {
		t.Fatalf("expected non-email id unchanged, got %q", got)
	}
}
