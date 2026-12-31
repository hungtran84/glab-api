package db

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"cloud.google.com/go/cloudsqlconn"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func validateCloudSQLConfig(cfg Config) error {
	parts := strings.Split(cfg.CloudSQLInstance, ":")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return fmt.Errorf("CLOUDSQL_INSTANCE must be project:region:instance, got %q", cfg.CloudSQLInstance)
	}
	if cfg.DBUser == "" {
		return errors.New("DB_USER is required when CLOUDSQL_INSTANCE is set")
	}
	if cfg.DBName == "" {
		return errors.New("DB_NAME is required when CLOUDSQL_INSTANCE is set")
	}
	return nil
}

func buildCloudSQLPGXConfig(cfg Config, dial func(ctx context.Context, network, addr string) (net.Conn, error)) (*pgx.ConnConfig, error) {
	// Cloud SQL Go Connector wraps the connection in mTLS, so disable pgx's
	// own TLS negotiation to avoid double-TLS or fallback attempts.
	pcfg, err := pgx.ParseConfig("host=localhost port=5432 sslmode=disable")
	if err != nil {
		return nil, fmt.Errorf("cloudsql pgx config: %w", err)
	}
	pcfg.User = cfg.DBUser
	pcfg.Database = cfg.DBName
	if !cfg.CloudSQLIAMAuth && cfg.DBPassword != "" {
		pcfg.Password = cfg.DBPassword
	}
	if cfg.SimpleProtocol {
		pcfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	}
	if dial != nil {
		pcfg.DialFunc = dial
	}
	return pcfg, nil
}

func openCloudSQLPostgres(ctx context.Context, cfg Config) (*DB, error) {
	if err := validateCloudSQLConfig(cfg); err != nil {
		return nil, err
	}
	var dialerOpts []cloudsqlconn.Option
	if cfg.CloudSQLIAMAuth {
		dialerOpts = append(dialerOpts, cloudsqlconn.WithIAMAuthN())
	}
	if cfg.CloudSQLPrivateIP {
		dialerOpts = append(dialerOpts, cloudsqlconn.WithDefaultDialOptions(cloudsqlconn.WithPrivateIP()))
	}
	dialer, err := cloudsqlconn.NewDialer(ctx, dialerOpts...)
	if err != nil {
		return nil, fmt.Errorf("cloudsql dialer: %w", err)
	}
	pcfg, err := buildCloudSQLPGXConfig(cfg, func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.Dial(ctx, cfg.CloudSQLInstance)
	})
	if err != nil {
		_ = dialer.Close()
		return nil, err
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
		_ = sqlDB.Close()
		_ = dialer.Close()
		msg := err.Error()
		if cfg.DBPassword != "" {
			msg = strings.ReplaceAll(msg, cfg.DBPassword, "xxxxx")
		}
		return nil, fmt.Errorf("cloudsql postgres: %s", msg)
	}
	return &DB{SQL: sqlDB, Driver: "postgres", closer: dialer}, nil
}
