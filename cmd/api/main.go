// Package main is the SuperCool Finances ledger service entrypoint.
//
// This binary wires a ledger.Service to an HTTP server, backed by either the
// in-memory store (for local dev / tests) or the Postgres store (production).
// Store selection is driven entirely by the DATABASE_URL env var:
//   - set   -> connect via pgx, use postgres.Store
//   - empty -> use memory.Store, seeding cash_in_USD / cash_out_USD at runtime
//
// Configuration is read from the environment with sensible defaults (see
// loadConfig). No config file is read; nothing is written to disk. Migrations
// are applied out-of-band (see DESIGN.md §3) — this binary does not manage
// schema.
//
// The process responds to SIGINT / SIGTERM by draining in-flight HTTP requests
// within SHUTDOWN_TIMEOUT and then closing the pgx pool (if any).
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	nethttp "net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	ledgerhttp "github.com/guevarnation/supercool-ledger/internal/http"
	"github.com/guevarnation/supercool-ledger/internal/ledger"
	"github.com/guevarnation/supercool-ledger/internal/metrics"
	"github.com/guevarnation/supercool-ledger/internal/storage/memory"
	"github.com/guevarnation/supercool-ledger/internal/storage/postgres"
)

// config holds all runtime configuration sourced from the environment.
// DatabaseURL is intentionally logged-as-presence-only elsewhere — it contains
// credentials and must not appear verbatim in logs.
type config struct {
	Port            string
	DatabaseURL     string
	LogLevel        string
	LogFormat       string
	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	IdleTimeout     time.Duration
	ShutdownTimeout time.Duration
}

// envOr returns the value of key, or def if key is unset or empty.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envDuration reads a duration from the environment with a default. The
// default must itself parse successfully — callers encode it as a literal
// like "10s", not a bare number.
func envDuration(key, def string) (time.Duration, error) {
	raw := envOr(key, def)
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %s=%q: %w", key, raw, err)
	}
	return d, nil
}

// loadConfig reads configuration from the environment. Unset variables take
// the documented defaults; malformed durations abort startup.
func loadConfig() (config, error) {
	readTO, err := envDuration("READ_TIMEOUT", "10s")
	if err != nil {
		return config{}, err
	}
	writeTO, err := envDuration("WRITE_TIMEOUT", "15s")
	if err != nil {
		return config{}, err
	}
	idleTO, err := envDuration("IDLE_TIMEOUT", "120s")
	if err != nil {
		return config{}, err
	}
	shutTO, err := envDuration("SHUTDOWN_TIMEOUT", "30s")
	if err != nil {
		return config{}, err
	}
	return config{
		Port:            envOr("PORT", "8080"),
		DatabaseURL:     os.Getenv("DATABASE_URL"),
		LogLevel:        envOr("LOG_LEVEL", "info"),
		LogFormat:       envOr("LOG_FORMAT", "json"),
		ReadTimeout:     readTO,
		WriteTimeout:    writeTO,
		IdleTimeout:     idleTO,
		ShutdownTimeout: shutTO,
	}, nil
}

// parseLogLevel maps a textual level to slog.Level. Unknown values default to
// Info; that's a deliberate "fail open for observability" — if an operator
// mistypes "INFOO", we'd rather log than go silent.
func parseLogLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// buildLogger constructs the process-wide slog.Logger per cfg. It does NOT
// install the logger as the default — the caller does that once, up top.
func buildLogger(cfg config) *slog.Logger {
	opts := &slog.HandlerOptions{Level: parseLogLevel(cfg.LogLevel)}
	var handler slog.Handler
	if strings.EqualFold(cfg.LogFormat, "text") {
		handler = slog.NewTextHandler(os.Stdout, opts)
	} else {
		handler = slog.NewJSONHandler(os.Stdout, opts)
	}
	return slog.New(handler)
}

// openStore selects and constructs the ledger store per cfg. It returns the
// store, a cleanup func (always non-nil — safe to defer), and any error.
// In postgres mode, cleanup closes the pool; in memory mode it's a no-op.
func openStore(ctx context.Context, cfg config, logger *slog.Logger) (ledger.Store, func(context.Context) error, func(), error) {
	if cfg.DatabaseURL != "" {
		pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
		if err != nil {
			return nil, nil, func() {}, fmt.Errorf("pgxpool.New: %w", err)
		}
		// Verify the pool is actually usable before declaring the store
		// "ready" — a bad DSN should fail fast, not on the first request.
		if err := pool.Ping(ctx); err != nil {
			pool.Close()
			return nil, nil, func() {}, fmt.Errorf("pool.Ping: %w", err)
		}
		logger.Info("connected to postgres")
		ping := func(ctx context.Context) error { return pool.Ping(ctx) }
		cleanup := func() { pool.Close() }
		return postgres.New(pool), ping, cleanup, nil
	}
	// Memory mode: readiness ping is a constant success.
	ping := func(ctx context.Context) error { return nil }
	return memory.New(), ping, func() {}, nil
}

// buildService wires the ledger.Service on top of the store. In memory mode
// the USD system accounts don't exist yet (the postgres migration seeds them
// at canonical UUIDs, but the in-memory store mints its own), so we create
// them here and inject their IDs via the Option pattern. In postgres mode
// the defaults baked into ledger.NewService (CashInUSDID / CashOutUSDID)
// point at the migration-seeded rows, so we pass no options.
//
// The metrics.Registry is threaded through so ledger_transfer_outcomes_total
// and ledger_reconciliation_last_status share a process-singleton registry
// with the HTTP middleware's http_requests_total / http_request_duration_seconds.
func buildService(ctx context.Context, cfg config, store ledger.Store, reg *metrics.Registry) (*ledger.Service, error) {
	if cfg.DatabaseURL != "" {
		return ledger.NewService(store, ledger.WithMetrics(reg)), nil
	}

	cashIn, err := store.CreateAccount(ctx, ledger.NewAccountInput{
		OwnerID:  uuid.Nil.String(),
		Currency: "USD",
		Type:     ledger.AccountTypeSystem,
	})
	if err != nil {
		return nil, fmt.Errorf("seed cash_in_USD: %w", err)
	}
	cashOut, err := store.CreateAccount(ctx, ledger.NewAccountInput{
		OwnerID:  uuid.Nil.String(),
		Currency: "USD",
		Type:     ledger.AccountTypeSystem,
	})
	if err != nil {
		return nil, fmt.Errorf("seed cash_out_USD: %w", err)
	}
	return ledger.NewService(store,
		ledger.WithCashInUSD(cashIn.ID),
		ledger.WithCashOutUSD(cashOut.ID),
		ledger.WithMetrics(reg),
	), nil
}

// devAuthTokens returns the hardcoded token map used by the stubbed auth
// middleware. The dev-admin token is the only one with RoleAdmin; the two
// user tokens have empty roles.
//
// REPLACE WITH REAL JWT/JWKS VALIDATION IN PRODUCTION. These tokens are
// committed to the repo and MUST NOT be reachable from a production build;
// the deployment pipeline should fail the build if LOG_FORMAT != "json" or
// if these token strings appear in a staging/prod environment.
func devAuthTokens() map[string]ledger.CallerContext {
	return map[string]ledger.CallerContext{
		"dev-admin-token":  {OwnerID: uuid.MustParse("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"), Role: ledger.RoleAdmin},
		"dev-user-1-token": {OwnerID: uuid.MustParse("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"), Role: ""},
		"dev-user-2-token": {OwnerID: uuid.MustParse("cccccccc-cccc-cccc-cccc-cccccccccccc"), Role: ""},
	}
}

// run is the testable body of main. It returns an error instead of calling
// os.Exit, so main() is free to be a two-line glue function and the
// wiring logic is at least in principle exercisable from a test.
func run(ctx context.Context) error {
	cfg, err := loadConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	logger := buildLogger(cfg)
	slog.SetDefault(logger)

	// Log resolved configuration at startup. DATABASE_URL is deliberately
	// replaced with a presence marker — its value contains credentials.
	dbMode := "memory"
	if cfg.DatabaseURL != "" {
		dbMode = "postgres"
	}
	logger.Info("starting server",
		"addr", ":"+cfg.Port,
		"database", dbMode,
		"log_level", cfg.LogLevel,
		"log_format", cfg.LogFormat,
		"read_timeout", cfg.ReadTimeout,
		"write_timeout", cfg.WriteTimeout,
		"idle_timeout", cfg.IdleTimeout,
		"shutdown_timeout", cfg.ShutdownTimeout,
	)

	store, pingFn, closeStore, err := openStore(ctx, cfg, logger)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer closeStore()

	// One process-singleton metrics registry shared by the ledger service
	// and the HTTP middleware, so HTTP + ledger samples render in a single
	// /metrics scrape. DESIGN.md §11.
	reg := metrics.NewRegistry()

	svc, err := buildService(ctx, cfg, store, reg)
	if err != nil {
		return fmt.Errorf("build service: %w", err)
	}

	// ledgerhttp.NewServer takes a Config struct. Returned *Server satisfies
	// http.Handler via ServeHTTP. The Ping function powers /readyz; for
	// memory mode it's a constant success, for postgres it calls pool.Ping.
	apiHandler := ledgerhttp.NewServer(ledgerhttp.Config{
		Service:  svc,
		Tokens:   ledgerhttp.AuthTokens(devAuthTokens()),
		Logger:   logger,
		Ping:     ledgerhttp.PingFunc(pingFn),
		Registry: reg,
	})

	srv := &nethttp.Server{
		Addr:         ":" + cfg.Port,
		Handler:      apiHandler,
		ReadTimeout:  cfg.ReadTimeout,
		WriteTimeout: cfg.WriteTimeout,
		IdleTimeout:  cfg.IdleTimeout,
	}

	// ListenAndServe blocks. We run it in a goroutine and use a channel to
	// surface startup errors (e.g. port already in use) to the main select.
	serverErrCh := make(chan error, 1)
	go func() {
		logger.Info("server listening", "addr", srv.Addr)
		err := srv.ListenAndServe()
		if err != nil && !errors.Is(err, nethttp.ErrServerClosed) {
			serverErrCh <- err
			return
		}
		serverErrCh <- nil
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	case err := <-serverErrCh:
		if err != nil {
			return fmt.Errorf("server error: %w", err)
		}
		// Clean exit from ListenAndServe without a shutdown signal is
		// unusual but not inherently fatal — log and return nil.
		logger.Info("server exited without signal")
		return nil
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("server shutdown error", "err", err)
		return fmt.Errorf("server shutdown: %w", err)
	}

	// Drain the server goroutine; it should have returned ErrServerClosed
	// which we translate to nil above. Avoids leaking the goroutine past
	// process exit and surfaces any lingering error.
	if err := <-serverErrCh; err != nil {
		logger.Error("server goroutine error after shutdown", "err", err)
		return err
	}

	logger.Info("shutdown complete")
	return nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx); err != nil {
		// If run() got far enough to install a logger, this line will be
		// structured. If loadConfig failed first, slog's default handler
		// still writes a visible line — good enough for a last-gasp error.
		slog.Error("fatal", "err", err)
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}
