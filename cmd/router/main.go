package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zer0-router/zer0/internal/catalog"
	"github.com/zer0-router/zer0/internal/db"
	"github.com/zer0-router/zer0/internal/keys"
	"github.com/zer0-router/zer0/internal/metadata"
	"github.com/zer0-router/zer0/internal/providers"
	"github.com/zer0-router/zer0/internal/server"
	"github.com/zer0-router/zer0/internal/zer0"
)

func main() {
	// ── Structured logger ────────────────────────────────────────────────────
	logLevel := slog.LevelInfo
	if os.Getenv("LOG_LEVEL") == "debug" {
		logLevel = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel})).With("service", "router0"))

	// ── Config from env ──────────────────────────────────────────────────────
	port := envOrDefault("PORT", "8080")
	databaseURL := mustEnv("DATABASE_URL")
	jwtSecret := mustEnv("JWT_SECRET")
	// AES_KEY encrypts stored provider keys. AES_KEY_PREVIOUS (optional) is the key
	// being rotated out: decrypt falls back to it and startup re-encrypts with AES_KEY.
	aesPreviousSet, err := keys.ValidateKeyConfig()
	if err != nil {
		slog.Error("encryption key config invalid (each key is 64 hex chars: openssl rand -hex 32)", "error", err)
		os.Exit(1)
	}

	// Zer0 is the only dashboard sign-in and every MCP tool call needs a verified
	// X-Zer0-Identity, so the service refuses to start without the Zer0 settings.
	zcfg, err := zer0.ConfigFromEnv(os.Getenv)
	if err != nil {
		slog.Error("zer0: required settings missing or invalid", "error", err)
		os.Exit(1)
	}

	// ── Migrations path ──────────────────────────────────────────────────────
	// MIGRATIONS_PATH overrides the default, which is derived from this source
	// file's location (correct for `go run`, wrong inside a container image).
	migrationsPath := os.Getenv("MIGRATIONS_PATH")
	if migrationsPath == "" {
		_, thisFile, _, _ := runtime.Caller(0)
		migrationsPath = filepath.Join(filepath.Dir(thisFile), "..", "..", "migrations")
	}

	// ── PostgreSQL ───────────────────────────────────────────────────────────
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	pool, err := db.NewPool(ctx, databaseURL)
	if err != nil {
		slog.Error("postgres: connect failed", "error", err)
		os.Exit(1)
	}
	defer pool.Close()
	slog.Info("postgres: connected")

	if err := db.RunMigrations(databaseURL, migrationsPath); err != nil {
		slog.Error("migrations: failed", "error", err)
		os.Exit(1)
	}
	slog.Info("migrations: up to date")

	// ── AES key rotation ─────────────────────────────────────────────────────
	// With AES_KEY_PREVIOUS set, rewrite every value still under the previous key
	// with AES_KEY. Counts only are logged. A failure is not fatal: decryption
	// keeps falling back to the previous key, and the next start retries.
	if aesPreviousSet {
		if _, err := keys.ReencryptAll(ctx, pool); err != nil {
			slog.Error("aes rotation: re-encryption incomplete; keep AES_KEY_PREVIOUS set", "error", err)
		} else {
			slog.Info("aes rotation: re-encryption pass complete; remove AES_KEY_PREVIOUS once undecryptable is 0")
		}
	}
	slog.Info("providers: registered", "providers", providers.ValidProviders())

	// ── Gateway ──────────────────────────────────────────────────────────────
	app := server.Build(server.Deps{Pool: pool, JWTSecret: jwtSecret, Zer0: &zcfg})

	// Cost backfill (SMA-159): re-price the request log with corrected prices,
	// once, before serving (Cloud Run grants CPU during start-up, not between
	// requests). Runs before the scheduler so its own catalog refresh is not raced.
	runCostBackfill(ctx, pool, app.Catalog, app.Discovery)

	// Background jobs: catalog refresh (startup pass for never-refreshed pairs,
	// then periodic) and hourly sweep of expired key-state rows.
	app.Scheduler.Start(ctx)
	// OpenRouter balance polling: once now, then every ROUTER0_BALANCE_POLL_SECONDS (600).
	app.Balance.Start(ctx)
	go func() {
		reconcileSpend(ctx, pool) // on startup, then hourly
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if n, err := app.KeyState.Sweep(ctx); err != nil {
					slog.Warn("keystate: sweep failed", "error", err)
				} else if n > 0 {
					slog.Info("keystate: swept expired rows", "count", n)
				}
				repriceStragglers(ctx, pool, app.Catalog)
				reconcileSpend(ctx, pool)
			}
		}
	}()

	srv := &http.Server{
		Addr:         ":" + port,
		Handler:      app.Handler,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 0, // streaming responses; per-attempt timeouts bound upstream calls
		IdleTimeout:  60 * time.Second,
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)

	go func() {
		slog.Info("server: starting", "port", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("server: listen error", "error", err)
			os.Exit(1)
		}
	}()

	<-quit
	slog.Info("server: shutting down")
	stop()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("server: shutdown error", "error", err)
	}
	// Flush buffered request-log records after in-flight requests have finished.
	if err := app.Close(shutdownCtx); err != nil {
		slog.Error("recorder: flush incomplete", "error", err)
	}
	slog.Info("server: stopped")
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func mustEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		slog.Error("missing required env var", "key", key)
		os.Exit(1)
	}
	return v
}

// reconcileSpend rebuilds this month's per-key spend counters from the request log.
func reconcileSpend(ctx context.Context, pool *pgxpool.Pool) {
	if n, err := metadata.Reconcile(ctx, pool, time.Now(), ""); err != nil {
		slog.Warn("spend: reconcile failed", "error", err)
	} else if n > 0 {
		slog.Info("spend: reconciled key counters", "count", n)
	}
}

// listingPricedProviders are the providers whose model listing carries prices
// (stored in the catalog). Their catalogs are refreshed before the backfill.
var listingPricedProviders = map[string]bool{"meshapi": true, "openrouter": true, "together": true}

// runCostBackfill runs the versioned cost backfill if it has not finished. It
// first refreshes the catalogs that carry listing prices; if any refresh fails
// it skips (recorded as partial) and retries at the next start, so rows are
// never priced from the built-in table when a listing price exists.
func runCostBackfill(ctx context.Context, pool *pgxpool.Pool, cat *catalog.Repository, disc *catalog.Discovery) {
	pending, err := metadata.BackfillPending(ctx, pool, metadata.CostBackfillName)
	if err != nil {
		slog.Warn("cost backfill: status check failed; skipped", "error", err)
		return
	}
	if !pending {
		return
	}
	bctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	pairs, err := cat.AllOrgProviders(bctx, false)
	if err != nil {
		slog.Warn("cost backfill: list catalogs failed; skipped", "error", err)
		metadata.MarkBackfillSkipped(ctx, pool, metadata.CostBackfillName, "list catalogs failed")
		return
	}
	for _, p := range pairs {
		if !listingPricedProviders[p.Provider] {
			continue
		}
		n, err := disc.RefreshProvider(bctx, p.OrgID, p.Provider)
		if err != nil && !errors.Is(err, catalog.ErrNoKeys) {
			slog.Warn("cost backfill: catalog refresh failed; skipped until next start", "org_id", p.OrgID, "provider", p.Provider, "error", err)
			metadata.MarkBackfillSkipped(ctx, pool, metadata.CostBackfillName, "catalog refresh failed for "+p.Provider)
			return
		}
		slog.Info("cost backfill: catalog refreshed", "org_id", p.OrgID, "provider", p.Provider, "models", n)
	}
	if _, err := metadata.Backfill(bctx, pool, metadata.CostBackfillName, true, cat.Pricing, time.Now()); err != nil {
		slog.Error("cost backfill: failed (nothing committed); retried at next start", "error", err)
	}
}

// repriceStragglers re-prices rows still without a confirmed price: rows an
// older revision logged during a rollout, or unknown rows whose model has since
// gained a price. Records a cost_backfills row only when something changed.
func repriceStragglers(ctx context.Context, pool *pgxpool.Pool, cat *catalog.Repository) {
	if pending, err := metadata.BackfillPending(ctx, pool, metadata.CostBackfillName); err != nil || pending {
		return // the versioned backfill has not run yet (it runs at start-up)
	}
	now := time.Now()
	if _, err := metadata.Backfill(ctx, pool, "reprice-"+now.UTC().Format("20060102T1504"), false, cat.Pricing, now); err != nil {
		slog.Warn("cost backfill: hourly re-price failed", "error", err)
	}
}
