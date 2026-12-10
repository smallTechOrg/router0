package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/jackc/pgx/v5/pgxpool"
)

// NewPool creates a pgx connection pool and verifies connectivity with a ping.
func NewPool(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("db: parse dsn: %w", err)
	}
	// DB_MAX_CONNS caps the pool (e.g. a small managed Postgres with a low
	// connection limit). Unset keeps pgx's default.
	if v := os.Getenv("DB_MAX_CONNS"); v != "" {
		n, convErr := strconv.Atoi(v)
		if convErr != nil || n < 1 {
			return nil, fmt.Errorf("db: DB_MAX_CONNS must be a positive integer, got %q", v)
		}
		cfg.MaxConns = int32(n)
	}

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("db: open pool: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("db: ping: %w", err)
	}

	return pool, nil
}

// RunMigrations runs all pending up-migrations from the given directory path.
//
// A database already migrated past the newest migration in the directory (clean,
// not dirty) is accepted with a warning instead of failing start-up: that is a
// rollback to an older revision after a newer one migrated, and refusing to start
// would turn a rollback of the LLM gateway into an outage. Migrations stay
// backward compatible with the previous release for this reason.
func RunMigrations(dsn, migrationsPath string) error {
	src := "file://" + migrationsPath

	m, err := migrate.New(src, dsn)
	if err != nil {
		return fmt.Errorf("db: create migrate instance: %w", err)
	}
	defer m.Close()

	if cur, dirty, verr := m.Version(); verr == nil && !dirty {
		latest, lerr := latestVersion(src)
		if lerr != nil {
			return fmt.Errorf("db: read migrations: %w", lerr)
		}
		if cur > latest {
			slog.Warn("migrations: database is newer than this build (rollback?); continuing without migrating",
				"database_version", cur, "latest_migration", latest)
			return nil
		}
	}

	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		return fmt.Errorf("db: run migrations: %w", err)
	}

	return nil
}

// latestVersion returns the highest migration version in the source.
func latestVersion(url string) (uint, error) {
	drv, err := source.Open(url)
	if err != nil {
		return 0, err
	}
	defer drv.Close()
	v, err := drv.First()
	if err != nil {
		return 0, err
	}
	for {
		next, err := drv.Next(v)
		if errors.Is(err, os.ErrNotExist) {
			return v, nil
		}
		if err != nil {
			return 0, err
		}
		v = next
	}
}
