// Package db provides an optional relational database connection for glab-api.
//
// Lab sessions themselves live in Kubernetes LabSession custom resources; this
// package only opens, migrates and health-checks the configured database.
//
//	DB_DRIVER=none|sqlite|postgres   (default none: no database connection)
//	DATABASE_URL=...                 sqlite: file path or file: URI; postgres: URL or DSN
//	DB_SIMPLE_PROTOCOL=true          postgres only: use the simple query protocol
//	                                 (no prepared statements), safe with PgBouncer
//	                                 transaction pooling such as Neon's pooler.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// DriverNone means no database is configured.
const DriverNone = "none"

// Config is read from the environment.
type Config struct {
	Driver            string
	URL               string
	SimpleProtocol    bool
	MaxOpenConns      int
	MaxIdleConns      int
	CloudSQLInstance  string
	CloudSQLIAMAuth   bool
	CloudSQLPrivateIP bool
	DBUser            string
	DBName            string
	DBPassword        string
}

// DB is an opened database.
type DB struct {
	SQL    *sql.DB
	Driver string
	closer io.Closer
}

// ConfigFromEnv reads DB_DRIVER, DATABASE_URL and DB_SIMPLE_PROTOCOL.
func ConfigFromEnv() (Config, error) {
	driver := strings.ToLower(strings.TrimSpace(os.Getenv("DB_DRIVER")))
	if driver == "" {
		driver = DriverNone
	}
	switch driver {
	case DriverNone, "sqlite", "postgres":
	default:
		return Config{}, fmt.Errorf("unsupported DB_DRIVER %q (want none, sqlite or postgres)", driver)
	}
	simple, _ := strconv.ParseBool(os.Getenv("DB_SIMPLE_PROTOCOL"))
	iamAuth, _ := strconv.ParseBool(os.Getenv("CLOUDSQL_IAM_AUTH"))
	privateIP, _ := strconv.ParseBool(os.Getenv("CLOUDSQL_PRIVATE_IP"))
	return Config{
		Driver:            driver,
		URL:               strings.TrimSpace(os.Getenv("DATABASE_URL")),
		SimpleProtocol:    simple,
		MaxOpenConns:      envInt("DB_MAX_OPEN_CONNS", 10),
		MaxIdleConns:      envInt("DB_MAX_IDLE_CONNS", 2),
		CloudSQLInstance:  strings.TrimSpace(os.Getenv("CLOUDSQL_INSTANCE")),
		CloudSQLIAMAuth:   iamAuth,
		CloudSQLPrivateIP: privateIP,
		DBUser:            strings.TrimSpace(os.Getenv("DB_USER")),
		DBName:            strings.TrimSpace(os.Getenv("DB_NAME")),
		DBPassword:        os.Getenv("DB_PASSWORD"),
	}, nil
}

func envInt(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// Open connects to the configured database and verifies the connection.
// It returns (nil, nil) when the driver is none.
func Open(ctx context.Context, cfg Config) (*DB, error) {
	switch cfg.Driver {
	case "", DriverNone:
		return nil, nil
	case "sqlite":
		return openSQLite(ctx, cfg)
	case "postgres":
		return openPostgres(ctx, cfg)
	default:
		return nil, fmt.Errorf("unsupported DB_DRIVER %q", cfg.Driver)
	}
}

func openSQLite(ctx context.Context, cfg Config) (*DB, error) {
	dsn := cfg.URL
	if dsn == "" {
		dsn = "/tmp/kubelab.db"
	}
	if !strings.HasPrefix(dsn, "file:") {
		dsn = "file:" + dsn
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	dsn += sep + "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// SQLite allows a single writer; one connection avoids "database is locked".
	sqlDB.SetMaxOpenConns(1)
	if err := ping(ctx, sqlDB); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("sqlite: %w", err)
	}
	return &DB{SQL: sqlDB, Driver: "sqlite"}, nil
}

func openPostgres(ctx context.Context, cfg Config) (*DB, error) {
	if cfg.CloudSQLInstance != "" {
		return openCloudSQLPostgres(ctx, cfg)
	}
	if cfg.URL == "" {
		return nil, errors.New("DATABASE_URL is required when DB_DRIVER=postgres")
	}
	pcfg, err := pgx.ParseConfig(cfg.URL)
	if err != nil {
		// Do not wrap the error text: it may echo parts of the URL, including the password.
		return nil, errors.New("DATABASE_URL is not a valid postgres connection string")
	}
	if cfg.SimpleProtocol {
		pcfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	}
	sqlDB := stdlib.OpenDB(*pcfg)
	maxOpen := cfg.MaxOpenConns
	if maxOpen <= 0 {
		maxOpen = 10
	}
	sqlDB.SetMaxOpenConns(maxOpen)
	sqlDB.SetMaxIdleConns(cfg.MaxIdleConns)
	sqlDB.SetConnMaxLifetime(30 * time.Minute)
	sqlDB.SetConnMaxIdleTime(5 * time.Minute)
	if err := ping(ctx, sqlDB); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("postgres: %w", redact(err, cfg.URL))
	}
	return &DB{SQL: sqlDB, Driver: "postgres"}, nil
}

func ping(ctx context.Context, sqlDB *sql.DB) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return sqlDB.PingContext(ctx)
}

// redact removes credentials from an error message.
func redact(err error, rawURL string) error {
	msg := err.Error()
	if u, perr := url.Parse(rawURL); perr == nil && u.User != nil {
		if pw, ok := u.User.Password(); ok && pw != "" {
			msg = strings.ReplaceAll(msg, pw, "xxxxx")
		}
	}
	return errors.New(msg)
}

// Close closes the pool.
func (d *DB) Close() error {
	if d == nil {
		return nil
	}
	var firstErr error
	if d.SQL != nil {
		firstErr = d.SQL.Close()
	}
	if d.closer != nil {
		if err := d.closer.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

type migration struct {
	version int
	name    string
	sqlite  string
	pg      string
}

// migrations are applied in order, once each, and recorded in schema_migrations.
var migrations = []migration{
	{
		version: 1,
		name:    "platform_metadata",
		sqlite: `CREATE TABLE IF NOT EXISTS platform_metadata (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL,
	updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);`,
		pg: `CREATE TABLE IF NOT EXISTS platform_metadata (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL,
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);`,
	},
}

// migrationLockID is an arbitrary key for the Postgres advisory lock that
// serializes migrations when several API replicas start together.
const migrationLockID = 7241983

// Migrate applies pending migrations. It is safe to run repeatedly and from
// several replicas at the same time.
//
// Postgres migrations run in one transaction guarded by pg_advisory_xact_lock,
// a transaction-scoped lock, so it also works through a transaction pooler such
// as PgBouncer or Neon's pooled endpoint. SQLite uses BEGIN IMMEDIATE.
func (d *DB) Migrate(ctx context.Context) error {
	if d == nil {
		return nil
	}
	conn, err := d.SQL.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if d.Driver == "sqlite" {
		if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			return fmt.Errorf("begin migration transaction: %w", err)
		}
	} else if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return fmt.Errorf("begin migration transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if d.Driver == "postgres" {
		if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", migrationLockID); err != nil {
			return fmt.Errorf("acquire migration lock: %w", err)
		}
	}

	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL
)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	for _, m := range migrations {
		var n int
		if err := conn.QueryRowContext(ctx, d.rebind("SELECT COUNT(*) FROM schema_migrations WHERE version = ?"), m.version).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		stmt := m.sqlite
		if d.Driver == "postgres" {
			stmt = m.pg
		}
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("migration %d %s: %w", m.version, m.name, err)
		}
		if _, err := conn.ExecContext(ctx, d.rebind("INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)"),
			m.version, m.name, time.Now().UTC().Format(time.RFC3339)); err != nil {
			return fmt.Errorf("record migration %d: %w", m.version, err)
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit migrations: %w", err)
	}
	committed = true
	return nil
}

func (d *DB) rebind(q string) string {
	if d.Driver != "postgres" {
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

// SchemaVersion returns the highest applied migration version.
func (d *DB) SchemaVersion(ctx context.Context) (int, error) {
	var v sql.NullInt64
	err := d.SQL.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_migrations").Scan(&v)
	if err != nil {
		return 0, err
	}
	return int(v.Int64), nil
}

// Ping checks the connection.
func (d *DB) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return d.SQL.PingContext(ctx)
}
