package db_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/jackc/pgx/v5"
)

// TestMigration31RequestKindSearch migrates a throwaway database to 31, logs
// one request of each kind, and checks that down keeps the search row as chat
// with its cost (the spend counters are rebuilt from this table) and that up
// can be applied again.
func TestMigration31RequestKindSearch(t *testing.T) {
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
	name := fmt.Sprintf("r0_mig31_%d", time.Now().UnixNano())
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
	m, err := migrate.New("file://"+filepath.Join(filepath.Dir(f), "..", "..", "migrations"), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if err := m.Migrate(30); err != nil {
		t.Fatal("to 30:", err)
	}

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var org string
	if err := conn.QueryRow(ctx, `INSERT INTO orgs (name) VALUES ('mig') RETURNING id`).Scan(&org); err != nil {
		t.Fatal(err)
	}
	insert := func(id, kind string) error {
		_, err := conn.Exec(ctx, `INSERT INTO request_metadata (org_id, zer0_request_id, provider, model, canonical_model, status, kind, estimated_cost_usd)
		                          VALUES ($1,$2,'tavily','search-basic','web-search','success',$3,0.008)`, org, id, kind)
		return err
	}
	check := func(id, kind string) {
		t.Helper()
		var gotKind, model string
		var cost float64
		if err := conn.QueryRow(ctx, `SELECT kind, canonical_model, estimated_cost_usd::float8 FROM request_metadata WHERE zer0_request_id=$1`,
			id).Scan(&gotKind, &model, &cost); err != nil {
			t.Fatal(id, err)
		}
		if gotKind != kind || model != "web-search" || cost != 0.008 {
			t.Fatalf("%s: kind=%s model=%s cost=%v, want kind %s", id, gotKind, model, cost, kind)
		}
	}
	if err := insert("r0-early", "search"); err == nil {
		t.Fatal("search accepted before 31")
	}

	if err := m.Migrate(31); err != nil {
		t.Fatal("to 31:", err)
	}
	for _, kind := range []string{"chat", "embedding", "search"} {
		if err := insert("r0-"+kind, kind); err != nil {
			t.Fatal(kind, err)
		}
		check("r0-"+kind, kind)
	}
	if err := insert("r0-bogus", "bogus"); err == nil {
		t.Fatal("unknown kind accepted at 31")
	}

	if err := m.Migrate(30); err != nil {
		t.Fatal("down to 30:", err)
	}
	check("r0-search", "chat")
	check("r0-embedding", "embedding")
	if err := insert("r0-late", "search"); err == nil {
		t.Fatal("search accepted after down")
	}

	if err := m.Migrate(31); err != nil {
		t.Fatal("re-up:", err)
	}
	check("r0-search", "chat") // up does not restore the kind
	if err := insert("r0-again", "search"); err != nil {
		t.Fatal(err)
	}
}
