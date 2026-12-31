package main

import (
	"context"
	"errors"
	"github.com/hungtran84/glab-api/scenarios"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hungtran84/glab-api/internal/account"
	"github.com/hungtran84/glab-api/internal/auth"
	"github.com/hungtran84/glab-api/internal/db"
	"github.com/hungtran84/glab-api/internal/httpapi"
	"github.com/hungtran84/glab-api/internal/k8s"
	"github.com/hungtran84/glab-api/internal/telemetry"
)

func main() {
	stdoutHandler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})
	telProvider, telErr := telemetry.Init(context.Background(), "glab-api", "v0.8.0")
	logger := telemetry.NewLogger(stdoutHandler, telProvider, "glab-api")
	if telErr != nil {
		logger.Warn("opentelemetry init failed, continuing without telemetry", "err", telErr)
	} else if telProvider != nil && telProvider.Enabled {
		logger.Info("opentelemetry enabled")
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	// Default to session auth: lab endpoints require a signed-in user.
	authMode := os.Getenv("AUTH_MODE")
	if authMode == "" {
		authMode = "session"
	}
	authSecret := os.Getenv("AUTH_SECRET")
	if authMode != "dev-bypass" && authSecret == "" {
		logger.Error("AUTH_SECRET is required when AUTH_MODE is not dev-bypass")
		os.Exit(1)
	}

	maxActiveLabs := envInt("MAX_ACTIVE_LABS", 2)
	maxActiveLabsPerUser := envInt("MAX_ACTIVE_LABS_PER_USER", 1)

	sessionNS := os.Getenv("SESSION_NAMESPACE")
	if sessionNS == "" {
		sessionNS = "glab-platform"
	}

	webUpstream := os.Getenv("WEB_UPSTREAM_URL")

	turnstileEnabled := strings.EqualFold(os.Getenv("TURNSTILE_ENABLED"), "true")
	turnstileSecret := os.Getenv("TURNSTILE_SECRET")
	var turnstileHostnames []string
	for _, h := range strings.Split(os.Getenv("TURNSTILE_HOSTNAMES"), ",") {
		if h = strings.TrimSpace(h); h != "" {
			turnstileHostnames = append(turnstileHostnames, h)
		}
	}
	turnstileAction := os.Getenv("TURNSTILE_ACTION")
	if turnstileAction == "" {
		turnstileAction = httpapi.TurnstileAction
	}
	if turnstileEnabled && (turnstileSecret == "" || len(turnstileHostnames) == 0) {
		// Fail closed: keep Turnstile enabled so every create request is rejected
		// until the secret and hostnames are configured.
		logger.Error("TURNSTILE_ENABLED is true but TURNSTILE_SECRET or TURNSTILE_HOSTNAMES is missing; lab creation will be rejected")
	}

	dbCfg, err := db.ConfigFromEnv()
	if err != nil {
		logger.Error("invalid database configuration", "error", err)
		os.Exit(1)
	}
	database, err := db.Open(context.Background(), dbCfg)
	if err != nil {
		logger.Error("unable to connect to database", "driver", dbCfg.Driver, "error", err)
		os.Exit(1)
	}
	defer database.Close()
	if database != nil {
		if err := database.Migrate(context.Background()); err != nil {
			logger.Error("database migration failed", "driver", database.Driver, "error", err)
			os.Exit(1)
		}
		version, _ := database.SchemaVersion(context.Background())
		logger.Info("database ready", "driver", database.Driver, "schemaVersion", version, "simpleProtocol", dbCfg.SimpleProtocol)
	}

	src, err := scenarios.Load()
	if err != nil {
		logger.Error("unable to load scenarios", "error", err)
		os.Exit(1)
	}
	scenarios.SetSource(src)
	logger.Info("scenario source loaded", "type", src.Type, "version", src.Version, "count", len(src.IDs))

	var store k8s.SessionStore
	if cs, err := k8s.NewInClusterStore(sessionNS); err != nil {
		logger.Warn("in-cluster k8s config unavailable, running in stub mode", "err", err)
	} else {
		store = cs
		logger.Info("connected to in-cluster Kubernetes API", "sessionNamespace", sessionNS)
	}

	accountCfg := account.ConfigFromEnv()
	var accountStore *account.Store
	if database != nil {
		accountStore = account.NewStore(database, accountCfg)
		logger.Info("account module enabled", "signupBonus", accountCfg.SignupBonus, "devSignupBonus", accountCfg.DevSignupBonus, "defaultLabCost", accountCfg.DefaultLabCost, "admins", len(accountCfg.AdminEmails))
	}

	reconcileCtx, cancelReconcile := context.WithCancel(context.Background())
	defer cancelReconcile()
	if accountStore != nil && store != nil {
		accountStore.StartReconciler(reconcileCtx, store, 15*time.Second, logger)
	}

	srv := &http.Server{
		Addr: ":" + port,
		Handler: httpapi.NewMux(logger, auth.Config{Mode: authMode, Secret: authSecret}, httpapi.Options{
			Store:                store,
			WebUpstreamURL:       webUpstream,
			MaxActiveLabs:        maxActiveLabs,
			MaxActiveLabsPerUser: maxActiveLabsPerUser,
			DatabaseDriver:       dbCfg.Driver,
			DatabasePing:         databasePing(database),
			Account:              accountStore,
			DefaultLabCost:       accountCfg.DefaultLabCost,
			Turnstile: httpapi.TurnstileConfig{
				Enabled:   turnstileEnabled,
				Secret:    turnstileSecret,
				Hostnames: turnstileHostnames,
				Action:    turnstileAction,
			},
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		logger.Info("starting glab-api", "addr", srv.Addr, "authMode", authMode, "webUpstream", webUpstream,
			"maxActiveLabs", maxActiveLabs, "maxActiveLabsPerUser", maxActiveLabsPerUser)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server error", "err", err)
			os.Exit(1)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	logger.Info("shutting down glab-api")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		logger.Error("graceful shutdown failed", "err", err)
	}
	if err := telProvider.Shutdown(ctx); err != nil {
		logger.Warn("opentelemetry shutdown failed", "err", err)
	}
}

func envInt(name string, def int) int {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return def
	}
	return n
}

func databasePing(d *db.DB) func(context.Context) error {
	if d == nil {
		return nil
	}
	return d.Ping
}
