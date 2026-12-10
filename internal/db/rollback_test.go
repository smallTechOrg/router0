package db_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zer0-router/zer0/internal/db"
)

// TestRunMigrationsAfterRollback: a database migrated by a newer build is accepted
// by an older build (fewer migration files) instead of failing start-up, so rolling
// the gateway back to the previous revision keeps it serving.
func TestRunMigrationsAfterRollback(t *testing.T) {
	base := os.Getenv("DATABASE_URL")
	if base == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	name := fmt.Sprintf("r0_rollback_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Skipf("cannot create a scratch database: %v", err)
	}
	defer func() { _, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") }()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	dsn := u.String()

	_, f, _, _ := runtime.Caller(0)
	all := filepath.Join(filepath.Dir(f), "..", "..", "migrations")
	if err := db.RunMigrations(dsn, all); err != nil {
		t.Fatal("newer build:", err)
	}

	// The older build: every migration but the newest.
	entries, err := os.ReadDir(all)
	if err != nil {
		t.Fatal(err)
	}
	newest := ""
	for _, e := range entries {
		if v, _, ok := strings.Cut(e.Name(), "_"); ok && v > newest {
			newest = v
		}
	}
	older := t.TempDir()
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), newest+"_") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(all, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(older, e.Name()), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.RunMigrations(dsn, older); err != nil {
		t.Fatalf("older build must start on a newer database: %v", err)
	}
	// And the newer build again: nothing to do.
	if err := db.RunMigrations(dsn, all); err != nil {
		t.Fatal("newer build again:", err)
	}
}
