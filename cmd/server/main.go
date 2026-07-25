package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"aster-gateway/internal/apitoken"
	"aster-gateway/internal/app"
	"aster-gateway/internal/config"
	"aster-gateway/internal/identity"
	"aster-gateway/internal/logging"
	"aster-gateway/internal/storage/sqlstore"
)

func main() {
	cfg, err := config.FromEnv()
	if err != nil {
		slog.Error("configuration rejected", "error", err)
		os.Exit(1)
	}

	logger, err := logging.New(os.Stdout, cfg.Logging.Level)
	if err != nil {
		slog.Error("logger configuration rejected", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg, logger); err != nil {
		logger.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	store, err := sqlstore.Open(ctx, sqlstore.Options{
		Driver:       cfg.Database.Driver,
		DSN:          cfg.Database.DSN,
		MaxOpenConns: cfg.Database.MaxOpenConns,
		MaxIdleConns: cfg.Database.MaxIdleConns,
	})
	if err != nil {
		return fmt.Errorf("initialize persistence: %w", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			logger.Error("database close failed", "error", err)
		}
	}()
	logger.Info("database connected", "driver", cfg.Database.Driver)

	if err := store.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate persistence: %w", err)
	}
	logger.Info("database migrations complete")

	passwords, err := identity.NewPasswords(cfg.Auth.BcryptCost)
	if err != nil {
		return fmt.Errorf("initialize password security: %w", err)
	}
	tokens, err := identity.NewTokens(identity.TokenOptions{
		Secret: []byte(cfg.Auth.JWTSecret),
		Issuer: cfg.Auth.Issuer,
		TTL:    cfg.Auth.AccessTokenTTL,
	})
	if err != nil {
		return fmt.Errorf("initialize token security: %w", err)
	}
	identityService, err := identity.NewService(store, passwords, tokens)
	if err != nil {
		return fmt.Errorf("initialize identity service: %w", err)
	}
	if cfg.Auth.BootstrapAdminEmail != "" {
		admin, created, err := identityService.BootstrapAdmin(
			ctx,
			cfg.Auth.BootstrapAdminEmail,
			cfg.Auth.BootstrapAdminPassword,
		)
		if err != nil {
			return fmt.Errorf("bootstrap administrator: %w", err)
		}
		if created {
			logger.Info("administrator bootstrapped", "user_id", admin.ID, "email", admin.Email)
		}
	}
	apiTokenService, err := apitoken.NewService(store, apitoken.Options{})
	if err != nil {
		return fmt.Errorf("initialize API token service: %w", err)
	}

	server := &http.Server{
		Addr: cfg.HTTP.Addr,
		Handler: app.NewHandler(app.Dependencies{
			Info:      app.Info{Service: cfg.App.Name, Version: cfg.App.Version},
			Logger:    logger,
			Readiness: store,
			Identity:  identityService,
			APITokens: apiTokenService,
		}),
		ReadHeaderTimeout: cfg.HTTP.ReadHeaderTimeout,
		ReadTimeout:       cfg.HTTP.ReadTimeout,
		WriteTimeout:      cfg.HTTP.WriteTimeout,
		IdleTimeout:       cfg.HTTP.IdleTimeout,
	}

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("http server listening", "address", cfg.HTTP.Addr, "environment", cfg.App.Env, "version", cfg.App.Version)
		serveErr <- server.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serve HTTP: %w", err)
	case <-ctx.Done():
		logger.Info("shutdown requested")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.HTTP.ShutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown HTTP server: %w", err)
	}
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve HTTP during shutdown: %w", err)
	}
	return nil
}
