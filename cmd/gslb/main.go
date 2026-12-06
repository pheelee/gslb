// GSLB is a Global Server Load Balancer application.
package main

import (
	"context"
	"encoding/hex"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/pheelee/gslb/internal/auth"
	"github.com/pheelee/gslb/internal/config"
	"github.com/pheelee/gslb/internal/crypto"
	"github.com/pheelee/gslb/internal/db"
	"github.com/pheelee/gslb/internal/dns"
	"github.com/pheelee/gslb/internal/handlers"
	"github.com/pheelee/gslb/internal/health"
	"github.com/pheelee/gslb/internal/store"
	"github.com/pheelee/gslb/internal/types"
)

const (
	version     = "0.1.0"
	programName = "gslb"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func run() error {
	// Parse command line flags
	configPath := flag.String("config", "gslb.yaml", "config file path")
	showVersion := flag.Bool("version", false, "print version and exit")
	checkHealth := flag.Bool("healthcheck", false, "check the local HTTP server and exit")
	logJSON := flag.Bool("log-json", false, "output logs in JSON format")
	flag.Parse()

	// Handle version flag
	if *showVersion {
		fmt.Printf("%s version %s\n", programName, version)
		return nil
	}

	if *checkHealth {
		cfg, err := config.Load(*configPath)
		if err != nil {
			return fmt.Errorf("loading config: %w", err)
		}
		return probeHealth(cfg.ListenAddr)
	}

	// Setup structured logging
	var logHandler slog.Handler
	if *logJSON {
		logHandler = slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})
	} else {
		logHandler = slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})
	}
	slog.SetDefault(slog.New(logHandler))

	slog.Info("starting", "program", programName, "version", version)

	// Load configuration
	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	slog.Info("configuration loaded", "path", *configPath)

	// Initialize database
	database, err := db.NewDB(cfg.DatabasePath)
	if err != nil {
		return fmt.Errorf("connecting to database: %w", err)
	}
	defer database.Close()
	slog.Info("database connected", "path", cfg.DatabasePath)

	if err := db.Migrate(database); err != nil {
		return fmt.Errorf("running migrations: %w", err)
	}
	slog.Info("database migrations completed")

	// Initialize encryption (nil Encryptor disables encryption transparently)
	var enc *crypto.Encryptor
	if cfg.EncryptionKey != "" {
		key, err := hex.DecodeString(cfg.EncryptionKey)
		if err != nil {
			return fmt.Errorf("encryption_key must be a 64-character hex string (32 bytes): %w", err)
		}
		enc, err = crypto.NewEncryptor(key)
		if err != nil {
			return fmt.Errorf("initialising encryptor: %w", err)
		}
		slog.Info("DNS credential encryption enabled")
	} else {
		slog.Warn("DNS credential encryption disabled (no encryption_key configured)")
	}

	// Initialize store
	s := store.New(database, enc)

	slog.Info("DNS provider configured per-config (loaded from database at reconcile time)")

	// Create context for graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Setup signal handling for graceful shutdown
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	// Start GSLB service in a goroutine
	errCh := make(chan error, 1)
	go func() {
		errCh <- runService(ctx, cfg, s)
	}()

	// Wait for shutdown signal or service error
	select {
	case sig := <-sigCh:
		slog.Info("received signal, initiating graceful shutdown", "signal", sig)
		cancel()
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("service error: %w", err)
		}
		return nil
	}

	// Wait for service to shutdown with timeout
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	select {
	case <-shutdownCtx.Done():
		slog.Warn("shutdown timed out")
	case err := <-errCh:
		if err != nil {
			slog.Error("service error during shutdown", "error", err)
		}
	}

	slog.Info("shutdown complete")
	return nil
}

// runService runs the main GSLB service loop.
func runService(ctx context.Context, cfg *config.Config, s store.Store) error {
	slog.Info("service starting", "addr", cfg.ListenAddr, "health_workers", cfg.HealthCheckWorkers, "reconcile_interval", cfg.ReconcileInterval)

	healthEngine := health.NewEngine(cfg.HealthCheckWorkers)

	var h *handlers.Handlers
	if cfg.OIDC.Enabled {
		oidcSvc, err := auth.NewOIDCService(
			toAuthOIDCConfig(cfg.OIDC),
			toAuthJWTConfig(cfg.JWT),
			s,
		)
		if err != nil {
			return fmt.Errorf("initialising OIDC service: %w", err)
		}
		slog.Info("OIDC authentication enabled", "issuer", cfg.OIDC.Issuer)
		h = handlers.NewWithOIDC(s, healthEngine, oidcSvc)

		// Start session cleanup goroutine
		go sessionCleanupLoop(ctx, s)
	} else {
		slog.Info("OIDC authentication disabled")
		h = handlers.New(s, healthEngine)
	}

	// Audit log retention cleanup runs regardless of authentication mode.
	go auditLogCleanupLoop(ctx, s, cfg.AuditLogRetentionDays)

	// Health history aggregator — accumulates probe results into 5-minute buckets.
	agg := health.NewAggregator(s)
	agg.Start(ctx)
	go historyCleanupLoop(ctx, s, cfg.AuditLogRetentionDays)

	reconciler := dns.NewReconciler(nil, s, cfg.ReconcileInterval)
	reconciler.OnBackendSelected = agg.RecordSelection
	h.SetReconciler(reconciler)

	router := handlers.NewRouter(h)

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           router,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20, // 1 MB
	}

	healthEngine.Start()

	if err := reconciler.Start(ctx); err != nil {
		return fmt.Errorf("starting DNS reconciler: %w", err)
	}
	defer reconciler.Stop() //nolint:errcheck

	scheduler := health.NewScheduler(s, healthEngine, 10*time.Second)
	scheduler.SetAggregator(agg)
	if err := scheduler.Start(ctx); err != nil {
		return fmt.Errorf("starting health scheduler: %w", err)
	}
	scheduler.StartResultProcessor(ctx)

	errCh := make(chan error, 1)
	go func() {
		slog.Info("HTTP server listening", "addr", cfg.ListenAddr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		slog.Info("shutting down HTTP server")
		scheduler.Stop()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		return err
	}
}

// auditLogCleanupLoop removes audit log entries older than retentionDays.
// It runs once immediately on startup, then every hour.
func auditLogCleanupLoop(ctx context.Context, s store.Store, retentionDays int) {
	if retentionDays <= 0 {
		retentionDays = 30
	}
	retention := time.Duration(retentionDays) * 24 * time.Hour

	purge := func() {
		if n, err := s.DeleteOldAuditLogs(ctx, retention); err != nil {
			slog.Error("audit log cleanup failed", "error", err)
		} else if n > 0 {
			slog.Info("old audit logs purged", "count", n, "retention_days", retentionDays)
		}
	}

	purge() // run immediately on startup

	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			purge()
		}
	}
}

// sessionCleanupLoop periodically removes expired session records.
func sessionCleanupLoop(ctx context.Context, s store.Store) {
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n, err := s.CleanupExpiredSessions(ctx); err != nil {
				slog.Error("session cleanup failed", "error", err)
			} else if n > 0 {
				slog.Info("expired sessions cleaned up", "count", n)
			}
		}
	}
}

// historyCleanupLoop removes health_history rows older than retentionDays.
func historyCleanupLoop(ctx context.Context, s store.Store, retentionDays int) {
	if retentionDays <= 0 {
		retentionDays = 30
	}
	retention := time.Duration(retentionDays) * 24 * time.Hour

	purge := func() {
		if n, err := s.DeleteOldHealthHistory(ctx, retention); err != nil {
			slog.Error("health history cleanup failed", "error", err)
		} else if n > 0 {
			slog.Info("old health history purged", "count", n, "retention_days", retentionDays)
		}
	}

	purge()

	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			purge()
		}
	}
}

// toAuthOIDCConfig converts the config-package OIDC struct to the types package struct.
func toAuthOIDCConfig(c config.OIDCConfig) types.OIDCConfig {
	return types.OIDCConfig{
		Enabled:      c.Enabled,
		Issuer:       c.Issuer,
		ClientID:     c.ClientID,
		ClientSecret: c.ClientSecret,
		RedirectURL:  c.RedirectURL,
		Scopes:       c.Scopes,
		RolesClaim:   c.RolesClaim,
		DefaultRole:  c.DefaultRole,
	}
}

// toAuthJWTConfig converts the config-package JWT struct to the types package struct.
func toAuthJWTConfig(c config.JWTConfig) types.JWTConfig {
	return types.JWTConfig{
		Secret:         c.Secret,
		Expiry:         c.Expiry,
		CookieName:     c.CookieName,
		CookieSecure:   c.CookieSecure,
		CookieHTTPOnly: c.CookieHTTPOnly,
		CookieSameSite: c.CookieSameSite,
	}
}
