package db

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestSQLiteMigrationsIdempotent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "kubelab.db")
	for i := 0; i < 3; i++ {
		d, err := Open(ctx, Config{Driver: "sqlite", URL: path})
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		if err := d.Migrate(ctx); err != nil {
			t.Fatalf("migrate sqlite run %d: %v", i, err)
		}
		v, err := d.SchemaVersion(ctx)
		want := migrations[len(migrations)-1].version
		if err != nil || v != want {
			t.Fatalf("schema version = %d, err %v, want %d", v, err, want)
		}
		if err := d.Ping(ctx); err != nil {
			t.Fatalf("ping: %v", err)
		}
		d.Close()
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("sqlite file not created: %v", err)
	}
}

// TEST_DATABASE_URL enables the Postgres tests, for example
// postgres://postgres@127.0.0.1:55432/kubelab_test?sslmode=disable
func postgresURL(t *testing.T) string {
	u := os.Getenv("TEST_DATABASE_URL")
	if u == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	return u
}

func TestPostgresMigrationsIdempotent(t *testing.T) {
	ctx := context.Background()
	u := postgresURL(t)
	for _, simple := range []bool{false, true} {
		d, err := Open(ctx, Config{Driver: "postgres", URL: u, SimpleProtocol: simple, MaxOpenConns: 10, MaxIdleConns: 2})
		if err != nil {
			t.Fatalf("open postgres (simple=%v): %v", simple, err)
		}
		if _, err := d.SQL.ExecContext(ctx, "DROP TABLE IF EXISTS orders, packages, lab_runs, credit_ledger, users, platform_metadata, schema_migrations"); err != nil {
			t.Fatalf("reset: %v", err)
		}
		for i := 0; i < 3; i++ {
			if err := d.Migrate(ctx); err != nil {
				t.Fatalf("migrate postgres (simple=%v) run %d: %v", simple, i, err)
			}
		}
		// Concurrent startups.
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- d.Migrate(ctx)
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent migrate (simple=%v): %v", simple, err)
			}
		}
		var n int
		if err := d.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&n); err != nil || n != len(migrations) {
			t.Fatalf("schema_migrations rows = %d, err %v, want %d", n, err, len(migrations))
		}
		if _, err := d.SQL.ExecContext(ctx, "INSERT INTO platform_metadata (key, value) VALUES ($1, $2) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value", "k", "v"); err != nil {
			t.Fatalf("parameterized write (simple=%v): %v", simple, err)
		}
		d.Close()
	}
}

func TestPostgresURLErrorsDoNotLeakPassword(t *testing.T) {
	_, err := Open(context.Background(), Config{Driver: "postgres", URL: "postgres://user:secretpw@127.0.0.1:1/db?sslmode=disable&connect_timeout=2"})
	if err == nil {
		t.Fatal("expected connection error")
	}
	if contains(err.Error(), "secretpw") {
		t.Fatalf("error leaks password: %v", err)
	}
}

func contains(s, sub string) bool {
	return len(sub) > 0 && len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
