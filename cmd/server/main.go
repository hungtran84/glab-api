package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hungtran84/glab-api/internal/auth"
	"github.com/hungtran84/glab-api/internal/httpapi"
	"github.com/hungtran84/glab-api/internal/k8s"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	authMode := os.Getenv("AUTH_MODE")
	if authMode == "" {
		authMode = "dev-bypass"
	}

	sessionNS := os.Getenv("SESSION_NAMESPACE")
	if sessionNS == "" {
		sessionNS = "glab-platform"
	}

	webUpstream := os.Getenv("WEB_UPSTREAM_URL")

	var store k8s.SessionStore
	if cs, err := k8s.NewInClusterStore(sessionNS); err != nil {
		logger.Warn("in-cluster k8s config unavailable, running in stub mode", "err", err)
	} else {
		store = cs
		logger.Info("connected to in-cluster Kubernetes API", "sessionNamespace", sessionNS)
	}

	srv := &http.Server{
		Addr: ":" + port,
		Handler: httpapi.NewMux(logger, auth.Config{Mode: authMode}, httpapi.Options{
			Store:          store,
			WebUpstreamURL: webUpstream,
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		logger.Info("starting glab-api", "addr", srv.Addr, "authMode", authMode, "webUpstream", webUpstream)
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
}
