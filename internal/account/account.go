package account

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/hungtran84/glab-api/internal/auth"
	"github.com/hungtran84/glab-api/internal/db"
	"github.com/hungtran84/glab-api/internal/k8s"
	"github.com/hungtran84/glab-api/internal/telemetry"
)

// Ledger reasons.
const (
	ReasonSignupBonus = "signup_bonus"
	ReasonLabStart    = "lab_start"
	ReasonLabRefund   = "lab_refund"
	ReasonPurchase    = "purchase"
	ReasonAdminAdjust = "admin_adjust"
)

// Lab run end reasons.
const (
	EndReasonDone        = "done"
	EndReasonExpired     = "expired"
	EndReasonIdle        = "idle"
	EndReasonInterrupted = "interrupted"
	EndReasonUserStop    = "user_stop"
	EndReasonFailed      = "failed"
)

// ErrInsufficientBalance is returned when a user cannot afford a lab.
var ErrInsufficientBalance = errors.New("insufficient coin balance")

// ErrUserNotFound is returned when a requested user does not exist.
var ErrUserNotFound = errors.New("user not found")

// InsufficientBalanceError carries the user's current balance and the required cost.
type InsufficientBalanceError struct {
	Balance int
	Cost    int
}

func (e *InsufficientBalanceError) Error() string {
	return fmt.Sprintf("insufficient coins: need %d, have %d", e.Cost, e.Balance)
}

func (e *InsufficientBalanceError) Is(target error) bool {
	return target == ErrInsufficientBalance
}

// Config controls credit bonuses, default pricing, and seeded admins.
type Config struct {
	SignupBonus    int
	DevSignupBonus int
	DefaultLabCost int
	AdminEmails    map[string]bool
}

// ConfigFromEnv reads credit configuration from environment variables.
func ConfigFromEnv() Config {
	cfg := Config{
		SignupBonus:    envInt("CREDITS_SIGNUP_BONUS", 50),
		DevSignupBonus: envInt("CREDITS_DEV_SIGNUP_BONUS", 0),
		DefaultLabCost: envInt("CREDITS_DEFAULT_LAB_COST", 5),
		AdminEmails:    map[string]bool{},
	}
	for _, raw := range strings.Split(os.Getenv("CREDITS_ADMIN_EMAILS"), ",") {
		if e := strings.ToLower(strings.TrimSpace(raw)); e != "" {
			cfg.AdminEmails[e] = true
		}
	}
	return cfg
}

func envInt(name string, def int) int {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return def
}

// User represents a persisted user profile.
type User struct {
	ID          string    `json:"id"`
	Email       string    `json:"email"`
	Provider    string    `json:"provider"`
	Name        string    `json:"name"`
	AvatarURL   string    `json:"avatarUrl"`
	Role        string    `json:"role"`
	Status      string    `json:"status"`
	Balance     int       `json:"balance"`
	CreatedAt   time.Time `json:"createdAt"`
	LastLoginAt time.Time `json:"lastLoginAt"`
}

// LedgerEntry is one immutable row in credit_ledger.
type LedgerEntry struct {
	ID             string    `json:"id"`
	UserID         string    `json:"userId"`
	Delta          int       `json:"delta"`
	Reason         string    `json:"reason"`
	RefID          string    `json:"refId"`
	IdempotencyKey string    `json:"idempotencyKey"`
	CreatedAt      time.Time `json:"createdAt"`
}

// LabRun records one lab execution in lab_runs.
type LabRun struct {
	ID             string     `json:"id"`
	UserID         string     `json:"userId"`
	ScenarioID     string     `json:"scenarioId"`
	LabSessionName string     `json:"labSessionName"`
	Cost           int        `json:"cost"`
	Status         string     `json:"status"`
	StartedAt      time.Time  `json:"startedAt"`
	ReadyAt        *time.Time `json:"readyAt,omitempty"`
	EndedAt        *time.Time `json:"endedAt,omitempty"`
	EndReason      string     `json:"endReason,omitempty"`
	CheckPassed    bool       `json:"checkPassed"`
}

// Store persists user profiles, credit ledger entries, and lab runs.
type Store struct {
	db  *db.DB
	cfg Config
}

// NewStore creates an account Store backed by the opened database.
func NewStore(database *db.DB, cfg Config) *Store {
	if database == nil {
		return nil
	}
	if cfg.SignupBonus <= 0 && os.Getenv("CREDITS_SIGNUP_BONUS") == "" {
		cfg.SignupBonus = 50
	}
	if cfg.DefaultLabCost <= 0 {
		cfg.DefaultLabCost = 5
	}
	if cfg.AdminEmails == nil {
		cfg.AdminEmails = map[string]bool{}
	}
	return &Store{db: database, cfg: cfg}
}

// DefaultLabCost returns the fallback coin cost for scenarios without an explicit cost.
func (s *Store) DefaultLabCost() int {
	if s == nil || s.cfg.DefaultLabCost <= 0 {
		return 5
	}
	return s.cfg.DefaultLabCost
}

func (s *Store) rebind(q string) string {
	if s.db.Driver != "postgres" {
		return q
	}
	var b strings.Builder
	n := 0
	for _, c := range q {
		if c == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}

func (s *Store) nowParam(t time.Time) any {
	t = t.UTC()
	if s.db.Driver == "postgres" {
		return t
	}
	return t.Format(time.RFC3339Nano)
}

func parseTime(v any) time.Time {
	switch val := v.(type) {
	case time.Time:
		return val.UTC()
	case string:
		if t, err := time.Parse(time.RFC3339Nano, val); err == nil {
			return t.UTC()
		}
		if t, err := time.Parse(time.RFC3339, val); err == nil {
			return t.UTC()
		}
	case []byte:
		return parseTime(string(val))
	}
	return time.Time{}
}

func parseNullTime(v any) *time.Time {
	if v == nil {
		return nil
	}
	t := parseTime(v)
	if t.IsZero() {
		return nil
	}
	return &t
}

func (s *Store) bonusForProvider(provider string) int {
	if strings.EqualFold(provider, "dev") && s.cfg.DevSignupBonus > 0 {
		return s.cfg.DevSignupBonus
	}
	return s.cfg.SignupBonus
}

func (s *Store) isSeedAdmin(email string) bool {
	return s.cfg.AdminEmails[strings.ToLower(strings.TrimSpace(email))]
}

func (s *Store) lockSuffix() string {
	if s.db.Driver == "postgres" {
		return " FOR UPDATE"
	}
	return ""
}

// EnsureUser creates the user on first login (granting the idempotent signup bonus)
// or updates profile metadata and last_login_at on subsequent logins.
func (s *Store) EnsureUser(ctx context.Context, id auth.Identity) (*User, error) {
	email := strings.ToLower(strings.TrimSpace(id.Email))
	if email == "" {
		return nil, errors.New("email is required")
	}
	provider := strings.ToLower(strings.TrimSpace(id.Provider))
	if provider == "" {
		provider = "google"
	}
	now := time.Now().UTC()

	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	u, err := s.ensureUserTx(ctx, tx, email, provider, strings.TrimSpace(id.Name), strings.TrimSpace(id.AvatarURL), now)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return u, nil
}

func (s *Store) ensureUserTx(ctx context.Context, tx *sql.Tx, email, provider, name, avatarURL string, now time.Time) (*User, error) {
	role := "user"
	if s.isSeedAdmin(email) {
		role = "admin"
	}

	newID := uuid.NewString()
	_, err := tx.ExecContext(ctx, s.rebind(`
		INSERT INTO users (id, email, provider, name, avatar_url, role, status, balance, created_at, last_login_at)
		VALUES (?, ?, ?, ?, ?, ?, 'active', 0, ?, ?)
		ON CONFLICT (email) DO NOTHING
	`), newID, email, provider, name, avatarURL, role, s.nowParam(now), s.nowParam(now))
	if err != nil {
		return nil, fmt.Errorf("upsert user: %w", err)
	}

	var u User
	var createdRaw, lastLoginRaw any
	err = tx.QueryRowContext(ctx, s.rebind(`
		SELECT id, email, provider, name, avatar_url, role, status, balance, created_at, last_login_at
		FROM users WHERE email = ?`+s.lockSuffix()), email).Scan(
		&u.ID, &u.Email, &u.Provider, &u.Name, &u.AvatarURL, &u.Role, &u.Status, &u.Balance, &createdRaw, &lastLoginRaw,
	)
	if err != nil {
		return nil, fmt.Errorf("load user: %w", err)
	}
	u.CreatedAt = parseTime(createdRaw)
	u.LastLoginAt = parseTime(lastLoginRaw)

	updatedName := u.Name
	if name != "" {
		updatedName = name
	}
	updatedAvatar := u.AvatarURL
	if avatarURL != "" {
		updatedAvatar = avatarURL
	}
	updatedRole := u.Role
	if s.isSeedAdmin(email) {
		updatedRole = "admin"
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`
		UPDATE users SET name = ?, avatar_url = ?, role = ?, last_login_at = ? WHERE id = ?
	`), updatedName, updatedAvatar, updatedRole, s.nowParam(now), u.ID); err != nil {
		return nil, fmt.Errorf("update user login: %w", err)
	}
	u.Name = updatedName
	u.AvatarURL = updatedAvatar
	u.Role = updatedRole
	u.LastLoginAt = now

	bonus := s.bonusForProvider(u.Provider)
	if bonus > 0 {
		applied, err := s.insertLedgerTx(ctx, tx, u.ID, bonus, ReasonSignupBonus, "", "signup:"+u.ID, now)
		if err != nil {
			return nil, fmt.Errorf("grant signup bonus: %w", err)
		}
		if applied {
			u.Balance += bonus
		}
	}
	return &u, nil
}

func (s *Store) insertLedgerTx(ctx context.Context, tx *sql.Tx, userID string, delta int, reason, refID, idempotencyKey string, now time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx, s.rebind(`
		INSERT INTO credit_ledger (id, user_id, delta, reason, ref_id, idempotency_key, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (idempotency_key) DO NOTHING
	`), uuid.NewString(), userID, delta, reason, refID, idempotencyKey, s.nowParam(now))
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE users SET balance = balance + ? WHERE id = ?`), delta, userID); err != nil {
		return false, err
	}
	return true, nil
}

// GetUserByIDOrEmail finds a user by UUID or email address.
func (s *Store) GetUserByIDOrEmail(ctx context.Context, key string) (*User, error) {
	k := strings.TrimSpace(key)
	if k == "" {
		return nil, ErrUserNotFound
	}
	var u User
	var createdRaw, lastLoginRaw any
	err := s.db.SQL.QueryRowContext(ctx, s.rebind(`
		SELECT id, email, provider, name, avatar_url, role, status, balance, created_at, last_login_at
		FROM users WHERE id = ? OR email = ?
	`), k, strings.ToLower(k)).Scan(
		&u.ID, &u.Email, &u.Provider, &u.Name, &u.AvatarURL, &u.Role, &u.Status, &u.Balance, &createdRaw, &lastLoginRaw,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, err
	}
	u.CreatedAt = parseTime(createdRaw)
	u.LastLoginAt = parseTime(lastLoginRaw)
	return &u, nil
}

// ListLedger returns recent credit ledger entries for a user.
func (s *Store) ListLedger(ctx context.Context, userID string, limit int) ([]LedgerEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.SQL.QueryContext(ctx, s.rebind(`
		SELECT id, user_id, delta, reason, ref_id, idempotency_key, created_at
		FROM credit_ledger
		WHERE user_id = ?
		ORDER BY created_at DESC, id DESC
		LIMIT ?
	`), userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	entries := make([]LedgerEntry, 0)
	for rows.Next() {
		var e LedgerEntry
		var createdRaw any
		if err := rows.Scan(&e.ID, &e.UserID, &e.Delta, &e.Reason, &e.RefID, &e.IdempotencyKey, &createdRaw); err != nil {
			return nil, err
		}
		e.CreatedAt = parseTime(createdRaw)
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// ListLabRuns returns recent lab runs for a user.
func (s *Store) ListLabRuns(ctx context.Context, userID string, limit int) ([]LabRun, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.SQL.QueryContext(ctx, s.rebind(`
		SELECT id, user_id, scenario_id, labsession_name, cost, status, started_at, ready_at, ended_at, end_reason, check_passed
		FROM lab_runs
		WHERE user_id = ?
		ORDER BY started_at DESC, id DESC
		LIMIT ?
	`), userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	runs := make([]LabRun, 0)
	for rows.Next() {
		var r LabRun
		var startedRaw, readyRaw, endedRaw any
		if err := rows.Scan(&r.ID, &r.UserID, &r.ScenarioID, &r.LabSessionName, &r.Cost, &r.Status, &startedRaw, &readyRaw, &endedRaw, &r.EndReason, &r.CheckPassed); err != nil {
			return nil, err
		}
		r.StartedAt = parseTime(startedRaw)
		r.ReadyAt = parseNullTime(readyRaw)
		r.EndedAt = parseNullTime(endedRaw)
		runs = append(runs, r)
	}
	return runs, rows.Err()
}

// StartLabRun atomically verifies balance >= cost, deducts cost in credit_ledger,
// and creates a pending lab_runs row.
func (s *Store) StartLabRun(ctx context.Context, id auth.Identity, scenarioID string, cost int) (*LabRun, int, error) {
	if cost < 0 {
		cost = 0
	}
	email := strings.ToLower(strings.TrimSpace(id.Email))
	provider := strings.ToLower(strings.TrimSpace(id.Provider))
	if provider == "" {
		provider = "google"
	}
	now := time.Now().UTC()

	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()

	u, err := s.ensureUserTx(ctx, tx, email, provider, strings.TrimSpace(id.Name), strings.TrimSpace(id.AvatarURL), now)
	if err != nil {
		return nil, 0, err
	}
	if u.Balance < cost {
		return nil, u.Balance, &InsufficientBalanceError{Balance: u.Balance, Cost: cost}
	}

	runID := uuid.NewString()
	if cost > 0 {
		applied, err := s.insertLedgerTx(ctx, tx, u.ID, -cost, ReasonLabStart, runID, "lab:"+runID, now)
		if err != nil {
			return nil, 0, fmt.Errorf("deduct lab cost: %w", err)
		}
		if applied {
			u.Balance -= cost
		}
	}

	run := &LabRun{
		ID:         runID,
		UserID:     u.ID,
		ScenarioID: scenarioID,
		Cost:       cost,
		Status:     "Provisioning",
		StartedAt:  now,
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`
		INSERT INTO lab_runs (id, user_id, scenario_id, labsession_name, cost, status, started_at, end_reason, check_passed)
		VALUES (?, ?, ?, '', ?, ?, ?, '', FALSE)
	`), run.ID, run.UserID, run.ScenarioID, run.Cost, run.Status, s.nowParam(now)); err != nil {
		return nil, 0, fmt.Errorf("insert lab_run: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return run, u.Balance, nil
}

// AttachSession links a created Kubernetes LabSession name to its lab_runs row.
func (s *Store) AttachSession(ctx context.Context, runID, sessionName string) error {
	_, err := s.db.SQL.ExecContext(ctx, s.rebind(`
		UPDATE lab_runs SET labsession_name = ? WHERE id = ?
	`), sessionName, runID)
	return err
}

// FailStartAndRefund marks a run as failed and refunds its cost idempotently.
func (s *Store) FailStartAndRefund(ctx context.Context, runID string) error {
	now := time.Now().UTC()
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var userID string
	var cost int
	err = tx.QueryRowContext(ctx, s.rebind(`
		SELECT user_id, cost FROM lab_runs WHERE id = ?`+s.lockSuffix()), runID).Scan(&userID, &cost)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`
		UPDATE lab_runs SET status = 'Failed', end_reason = ?, ended_at = ? WHERE id = ? AND ended_at IS NULL
	`), EndReasonFailed, s.nowParam(now), runID); err != nil {
		return err
	}
	if cost > 0 {
		if _, err := s.insertLedgerTx(ctx, tx, userID, cost, ReasonLabRefund, runID, "refund:"+runID, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if cost > 0 {
		telemetry.RecordCoinsRefunded(ctx, cost, "create_failed")
	}
	return nil
}

// MarkUserStop records that the user explicitly stopped a lab session (no refund).
func (s *Store) MarkUserStop(ctx context.Context, sessionName string) error {
	now := time.Now().UTC()
	_, err := s.db.SQL.ExecContext(ctx, s.rebind(`
		UPDATE lab_runs
		SET status = 'Stopped', end_reason = ?, ended_at = ?
		WHERE labsession_name = ? AND ended_at IS NULL
	`), EndReasonUserStop, s.nowParam(now), sessionName)
	return err
}

// MarkCheckPassed records that the user passed the scenario verification check.
func (s *Store) MarkCheckPassed(ctx context.Context, sessionName string) error {
	_, err := s.db.SQL.ExecContext(ctx, s.rebind(`
		UPDATE lab_runs SET check_passed = TRUE WHERE labsession_name = ?
	`), sessionName)
	return err
}

// SyncSessionStatus updates the matching lab_runs row from the current LabSession
// status, issuing an idempotent full refund if the session was Interrupted or Failed.
func (s *Store) SyncSessionStatus(ctx context.Context, sess *k8s.Session) error {
	if s == nil || sess == nil || sess.SessionID == "" {
		return nil
	}
	now := time.Now().UTC()
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var runID, userID, scenarioID, curStatus string
	var cost int
	var startedRaw, readyRaw, endedRaw any
	err = tx.QueryRowContext(ctx, s.rebind(`
		SELECT id, user_id, scenario_id, cost, status, started_at, ready_at, ended_at
		FROM lab_runs WHERE labsession_name = ?`+s.lockSuffix()), sess.SessionID).Scan(
		&runID, &userID, &scenarioID, &cost, &curStatus, &startedRaw, &readyRaw, &endedRaw,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	alreadyEnded := parseNullTime(endedRaw) != nil
	hasReady := parseNullTime(readyRaw) != nil

	switch sess.Status {
	case "Ready":
		if !alreadyEnded && (!hasReady || curStatus != "Ready") {
			if !hasReady {
				_, err = tx.ExecContext(ctx, s.rebind(`UPDATE lab_runs SET status = 'Ready', ready_at = ? WHERE id = ?`), s.nowParam(now), runID)
			} else {
				_, err = tx.ExecContext(ctx, s.rebind(`UPDATE lab_runs SET status = 'Ready' WHERE id = ?`), runID)
			}
			if err != nil {
				return err
			}
		}
	case "Interrupted", "Failed":
		reason := EndReasonInterrupted
		if sess.Status == "Failed" {
			reason = EndReasonFailed
		}
		if !alreadyEnded {
			if _, err := tx.ExecContext(ctx, s.rebind(`
				UPDATE lab_runs SET status = ?, end_reason = ?, ended_at = ? WHERE id = ?
			`), sess.Status, reason, s.nowParam(now), runID); err != nil {
				return err
			}
		}
		if cost > 0 {
			if _, err := s.insertLedgerTx(ctx, tx, userID, cost, ReasonLabRefund, runID, "refund:"+runID, now); err != nil {
				return err
			}
		}
	case "Expired":
		if !alreadyEnded {
			reason := EndReasonExpired
			if strings.Contains(strings.ToLower(sess.Message), "idle") {
				reason = EndReasonIdle
			}
			if _, err := tx.ExecContext(ctx, s.rebind(`
				UPDATE lab_runs SET status = 'Expired', end_reason = ?, ended_at = ? WHERE id = ?
			`), reason, s.nowParam(now), runID); err != nil {
				return err
			}
		}
	default:
		if !alreadyEnded && sess.Status != "" && curStatus != sess.Status {
			if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE lab_runs SET status = ? WHERE id = ?`), sess.Status, runID); err != nil {
				return err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	if sess.Status == "Ready" && !alreadyEnded && !hasReady {
		startedAt := parseTime(startedRaw)
		if !startedAt.IsZero() {
			telemetry.RecordLabReady(ctx, now.Sub(startedAt).Seconds(), scenarioID)
		}
	}
	if (sess.Status == "Interrupted" || sess.Status == "Failed") && !alreadyEnded {
		telemetry.RecordLabInterrupted(ctx, scenarioID)
		if cost > 0 {
			telemetry.RecordCoinsRefunded(ctx, cost, strings.ToLower(sess.Status))
		}
	}
	return nil
}

// ReconcileOnce syncs all active lab_runs with the live Kubernetes LabSessions.
func (s *Store) ReconcileOnce(ctx context.Context, k8sStore k8s.SessionStore) error {
	if s == nil || k8sStore == nil {
		return nil
	}
	sessions, err := k8sStore.List(ctx)
	if err != nil {
		return err
	}
	var activeCount int64
	for i := range sessions {
		st := sessions[i].Status
		if st == "" || st == "Pending" || st == "Provisioning" || st == "Ready" {
			activeCount++
		}
	}
	telemetry.SetActiveLabs(activeCount)
	byName := make(map[string]*k8s.Session, len(sessions))
	for i := range sessions {
		sess := sessions[i]
		byName[sess.SessionID] = &sess
		if err := s.SyncSessionStatus(ctx, &sess); err != nil {
			return err
		}
	}

	rows, err := s.db.SQL.QueryContext(ctx, `
		SELECT id, labsession_name, check_passed FROM lab_runs
		WHERE ended_at IS NULL AND labsession_name != ''
	`)
	if err != nil {
		return err
	}
	type orphan struct {
		id          string
		sessionName string
		passed      bool
	}
	var orphans []orphan
	for rows.Next() {
		var o orphan
		if err := rows.Scan(&o.id, &o.sessionName, &o.passed); err != nil {
			rows.Close()
			return err
		}
		if _, ok := byName[o.sessionName]; !ok {
			orphans = append(orphans, o)
		}
	}
	rows.Close()

	now := time.Now().UTC()
	for _, o := range orphans {
		reason := EndReasonExpired
		status := "Expired"
		if o.passed {
			reason = EndReasonDone
			status = "Done"
		}
		if _, err := s.db.SQL.ExecContext(ctx, s.rebind(`
			UPDATE lab_runs SET status = ?, end_reason = ?, ended_at = ?
			WHERE id = ? AND ended_at IS NULL
		`), status, reason, s.nowParam(now), o.id); err != nil {
			return err
		}
	}
	return nil
}

// StartReconciler runs ReconcileOnce on a ticker until ctx is canceled.
func (s *Store) StartReconciler(ctx context.Context, k8sStore k8s.SessionStore, interval time.Duration, logger *slog.Logger) {
	if s == nil || k8sStore == nil {
		return
	}
	if interval <= 0 {
		interval = 15 * time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				if err := s.ReconcileOnce(rctx, k8sStore); err != nil && logger != nil {
					logger.Warn("lab_runs reconcile error", "err", err)
				}
				cancel()
			}
		}
	}()
}

// AdminAdjustCredits adds or subtracts coins for a user (idempotent by idempotencyKey).
func (s *Store) AdminAdjustCredits(ctx context.Context, targetKey string, delta int, note, idempotencyKey string) (*LedgerEntry, int, error) {
	if delta == 0 {
		return nil, 0, errors.New("delta must be non-zero")
	}
	if strings.TrimSpace(idempotencyKey) == "" {
		idempotencyKey = "admin:" + uuid.NewString()
	}
	now := time.Now().UTC()

	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()

	var userID string
	var balance int
	err = tx.QueryRowContext(ctx, s.rebind(`
		SELECT id, balance FROM users WHERE id = ? OR email = ?`+s.lockSuffix()),
		strings.TrimSpace(targetKey), strings.ToLower(strings.TrimSpace(targetKey)),
	).Scan(&userID, &balance)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, ErrUserNotFound
	}
	if err != nil {
		return nil, 0, err
	}

	applied, err := s.insertLedgerTx(ctx, tx, userID, delta, ReasonAdminAdjust, strings.TrimSpace(note), idempotencyKey, now)
	if err != nil {
		return nil, 0, err
	}
	if applied {
		balance += delta
	}

	var entry LedgerEntry
	var createdRaw any
	err = tx.QueryRowContext(ctx, s.rebind(`
		SELECT id, user_id, delta, reason, ref_id, idempotency_key, created_at
		FROM credit_ledger WHERE idempotency_key = ?
	`), idempotencyKey).Scan(&entry.ID, &entry.UserID, &entry.Delta, &entry.Reason, &entry.RefID, &entry.IdempotencyKey, &createdRaw)
	if err != nil {
		return nil, 0, err
	}
	entry.CreatedAt = parseTime(createdRaw)

	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return &entry, balance, nil
}
