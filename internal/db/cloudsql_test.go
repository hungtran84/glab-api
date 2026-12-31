package db

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestConfigFromEnvCloudSQL(t *testing.T) {
	t.Setenv("DB_DRIVER", "postgres")
	t.Setenv("CLOUDSQL_INSTANCE", "glab-dev-2712:asia-southeast1:kubelab-pg")
	t.Setenv("CLOUDSQL_IAM_AUTH", "true")
	t.Setenv("CLOUDSQL_PRIVATE_IP", "true")
	t.Setenv("DB_USER", "kubelab-api@glab-dev-2712.iam")
	t.Setenv("DB_NAME", "kubelab")

	cfg, err := ConfigFromEnv()
	if err != nil {
		t.Fatalf("ConfigFromEnv: %v", err)
	}
	if cfg.Driver != "postgres" {
		t.Fatalf("Driver = %q, want postgres", cfg.Driver)
	}
	if cfg.CloudSQLInstance != "glab-dev-2712:asia-southeast1:kubelab-pg" {
		t.Fatalf("CloudSQLInstance = %q", cfg.CloudSQLInstance)
	}
	if !cfg.CloudSQLIAMAuth || !cfg.CloudSQLPrivateIP {
		t.Fatalf("IAM=%v PrivateIP=%v, want true/true", cfg.CloudSQLIAMAuth, cfg.CloudSQLPrivateIP)
	}
	if cfg.DBUser != "kubelab-api@glab-dev-2712.iam" || cfg.DBName != "kubelab" {
		t.Fatalf("DBUser=%q DBName=%q", cfg.DBUser, cfg.DBName)
	}
}

func TestCloudSQLValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
	}{
		{
			name: "bad instance format",
			cfg:  Config{Driver: "postgres", CloudSQLInstance: "only-two:parts", DBUser: "u", DBName: "d"},
		},
		{
			name: "missing user",
			cfg:  Config{Driver: "postgres", CloudSQLInstance: "p:r:i", DBName: "d"},
		},
		{
			name: "missing db name",
			cfg:  Config{Driver: "postgres", CloudSQLInstance: "p:r:i", DBUser: "u"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Open(context.Background(), tc.cfg); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestBuildCloudSQLPGXConfig(t *testing.T) {
	cfg := Config{
		Driver:           "postgres",
		CloudSQLInstance: "p:r:i",
		CloudSQLIAMAuth:  true,
		DBUser:           "kubelab-api@p.iam",
		DBName:           "kubelab",
		DBPassword:       "should-not-be-used",
		SimpleProtocol:   true,
	}
	pcfg, err := buildCloudSQLPGXConfig(cfg, nil)
	if err != nil {
		t.Fatalf("buildCloudSQLPGXConfig: %v", err)
	}
	if pcfg.User != cfg.DBUser || pcfg.Database != cfg.DBName {
		t.Fatalf("user=%q db=%q", pcfg.User, pcfg.Database)
	}
	if pcfg.Password != "" {
		t.Fatalf("password should stay empty when IAM auth is enabled")
	}
	if pcfg.TLSConfig != nil {
		t.Fatalf("TLSConfig should be nil because Cloud SQL Go Connector handles mTLS")
	}
	if pcfg.DefaultQueryExecMode != pgx.QueryExecModeSimpleProtocol {
		t.Fatalf("DefaultQueryExecMode = %v, want simple protocol", pcfg.DefaultQueryExecMode)
	}
}

type fakeCloser struct{ closed bool }

func (f *fakeCloser) Close() error {
	f.closed = true
	return nil
}

func TestDBCloseClosesCloser(t *testing.T) {
	fc := &fakeCloser{}
	d := &DB{closer: fc}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !fc.closed {
		t.Fatal("expected closer.Close to be called")
	}
}
