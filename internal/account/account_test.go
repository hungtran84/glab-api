package account

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hungtran84/glab-api/internal/auth"
	"github.com/hungtran84/glab-api/internal/db"
	"github.com/hungtran84/glab-api/internal/k8s"
)

func newTestStore(t *testing.T, cfg Config) *Store {
	t.Helper()
	ctx := context.Background()
	d, err := db.Open(ctx, db.Config{
		Driver: "sqlite",
		URL:    filepath.Join(t.TempDir(), "test.db"),
	})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	return NewStore(d, cfg)
}

func TestSignupBonusIdempotency(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t, Config{
		SignupBonus: 50,
		AdminEmails: map[string]bool{"admin@example.com": true},
	})

	id := auth.Identity{Email: "Alice@Example.com", Name: "Alice", Provider: "google"}
	u1, err := store.EnsureUser(ctx, id)
	if err != nil {
		t.Fatalf("EnsureUser 1: %v", err)
	}
	if u1.Balance != 50 || u1.Role != "user" {
		t.Fatalf("unexpected user 1: %+v", u1)
	}

	u2, err := store.EnsureUser(ctx, id)
	if err != nil {
		t.Fatalf("EnsureUser 2: %v", err)
	}
	if u2.ID != u1.ID || u2.Balance != 50 {
		t.Fatalf("expected idempotent balance 50, got %+v", u2)
	}

	entries, err := store.ListLedger(ctx, u1.ID, 10)
	if err != nil {
		t.Fatalf("ListLedger: %v", err)
	}
	if len(entries) != 1 || entries[0].Reason != ReasonSignupBonus || entries[0].Delta != 50 {
		t.Fatalf("unexpected ledger: %+v", entries)
	}

	admin, err := store.EnsureUser(ctx, auth.Identity{Email: "admin@example.com", Provider: "google"})
	if err != nil {
		t.Fatalf("EnsureUser admin: %v", err)
	}
	if admin.Role != "admin" {
		t.Fatalf("expected role=admin, got %q", admin.Role)
	}
}

func TestInsufficientBalance(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t, Config{SignupBonus: 10})
	id := auth.Identity{Email: "low@example.com", Provider: "dev"}

	_, bal, err := store.StartLabRun(ctx, id, "cka-node-drain-maintenance", 15)
	if !errors.Is(err, ErrInsufficientBalance) {
		t.Fatalf("expected ErrInsufficientBalance, got %v", err)
	}
	if bal != 10 {
		t.Fatalf("expected balance 10, got %d", bal)
	}
}

func TestRefundRules(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t, Config{SignupBonus: 50})
	id := auth.Identity{Email: "bob@example.com", Provider: "dev"}

	// 1. User stop -> NO refund.
	run1, bal, err := store.StartLabRun(ctx, id, "linux-cpu-hog", 5)
	if err != nil || bal != 45 {
		t.Fatalf("StartLabRun 1: bal=%d err=%v", bal, err)
	}
	if err := store.AttachSession(ctx, run1.ID, "lab-stop-1"); err != nil {
		t.Fatalf("AttachSession 1: %v", err)
	}
	if err := store.MarkUserStop(ctx, "lab-stop-1"); err != nil {
		t.Fatalf("MarkUserStop: %v", err)
	}
	u, _ := store.GetUserByIDOrEmail(ctx, "bob@example.com")
	if u.Balance != 45 {
		t.Fatalf("user stop should not refund; got balance %d", u.Balance)
	}

	// 2. Interrupted -> FULL refund, idempotent on repeated syncs.
	run2, bal, err := store.StartLabRun(ctx, id, "k8s-crashloop-debug", 10)
	if err != nil || bal != 35 {
		t.Fatalf("StartLabRun 2: bal=%d err=%v", bal, err)
	}
	if err := store.AttachSession(ctx, run2.ID, "lab-int-2"); err != nil {
		t.Fatalf("AttachSession 2: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := store.SyncSessionStatus(ctx, &k8s.Session{
			SessionID: "lab-int-2",
			Status:    "Interrupted",
		}); err != nil {
			t.Fatalf("SyncSessionStatus %d: %v", i, err)
		}
	}
	u, _ = store.GetUserByIDOrEmail(ctx, "bob@example.com")
	if u.Balance != 45 {
		t.Fatalf("interrupted should refund once to 45; got %d", u.Balance)
	}

	// 3. Expired -> NO refund.
	run3, bal, err := store.StartLabRun(ctx, id, "linux-file-permissions", 5)
	if err != nil || bal != 40 {
		t.Fatalf("StartLabRun 3: bal=%d err=%v", bal, err)
	}
	if err := store.AttachSession(ctx, run3.ID, "lab-exp-3"); err != nil {
		t.Fatalf("AttachSession 3: %v", err)
	}
	if err := store.SyncSessionStatus(ctx, &k8s.Session{
		SessionID: "lab-exp-3",
		Status:    "Expired",
		Message:   "idle timeout reached",
	}); err != nil {
		t.Fatalf("SyncSessionStatus expired: %v", err)
	}
	u, _ = store.GetUserByIDOrEmail(ctx, "bob@example.com")
	if u.Balance != 40 {
		t.Fatalf("expired should not refund; got %d", u.Balance)
	}

	// 4. FailStartAndRefund -> FULL refund.
	run4, bal, err := store.StartLabRun(ctx, id, "postgres-role-grant", 5)
	if err != nil || bal != 35 {
		t.Fatalf("StartLabRun 4: bal=%d err=%v", bal, err)
	}
	if err := store.FailStartAndRefund(ctx, run4.ID); err != nil {
		t.Fatalf("FailStartAndRefund: %v", err)
	}
	u, _ = store.GetUserByIDOrEmail(ctx, "bob@example.com")
	if u.Balance != 40 {
		t.Fatalf("failed start should refund to 40; got %d", u.Balance)
	}

	runs, err := store.ListLabRuns(ctx, u.ID, 10)
	if err != nil || len(runs) != 4 {
		t.Fatalf("expected 4 runs, got %d (err=%v)", len(runs), err)
	}
}

func TestConcurrentStartsDoNotOverspend(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t, Config{SignupBonus: 20})
	id := auth.Identity{Email: "race@example.com", Provider: "dev"}
	if _, err := store.EnsureUser(ctx, id); err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}

	const workers = 10
	const cost = 10
	var succeeded atomic.Int32
	var insufficient atomic.Int32
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			_, _, err := store.StartLabRun(ctx, id, "k8s-crashloop-debug", cost)
			if err == nil {
				succeeded.Add(1)
			} else if errors.Is(err, ErrInsufficientBalance) {
				insufficient.Add(1)
			} else {
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()

	if succeeded.Load() != 2 || insufficient.Load() != workers-2 {
		t.Fatalf("expected 2 succeeded and %d insufficient, got %d / %d", workers-2, succeeded.Load(), insufficient.Load())
	}
	u, _ := store.GetUserByIDOrEmail(ctx, "race@example.com")
	if u.Balance != 0 {
		t.Fatalf("expected final balance 0, got %d", u.Balance)
	}
}

func TestAdminAdjustCreditsIdempotency(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t, Config{SignupBonus: 50})
	u, err := store.EnsureUser(ctx, auth.Identity{Email: "target@example.com", Provider: "google"})
	if err != nil {
		t.Fatalf("EnsureUser: %v", err)
	}

	_, bal1, err := store.AdminAdjustCredits(ctx, u.ID, 100, "promo", "admin-promo-1")
	if err != nil || bal1 != 150 {
		t.Fatalf("AdminAdjustCredits 1: bal=%d err=%v", bal1, err)
	}
	_, bal2, err := store.AdminAdjustCredits(ctx, u.Email, 100, "promo", "admin-promo-1")
	if err != nil || bal2 != 150 {
		t.Fatalf("AdminAdjustCredits 2: bal=%d err=%v", bal2, err)
	}
}
