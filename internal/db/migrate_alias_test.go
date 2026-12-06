package db_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/jackc/pgx/v5"
)

// TestMigration27AliasRouting migrates a throwaway database to 26, writes
// single-target aliases the old way, applies 000027 and checks every alias
// became one any-provider ordered step with chat plus the capabilities its
// model is not known to lack; then migrates down and checks the aliases are
// single-target again.
func TestMigration27AliasRouting(t *testing.T) {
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
	name := fmt.Sprintf("r0_mig27_%d", time.Now().UnixNano())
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
	if err := m.Migrate(26); err != nil {
		t.Fatal("to 26:", err)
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
	for _, q := range []string{
		`INSERT INTO org_model_aliases (org_id, alias, canonical_model) VALUES ($1,'fast','llama-3.3-70b')`,
		`INSERT INTO org_model_aliases (org_id, alias, canonical_model) VALUES ($1,'later','not-listed-yet')`,
		`INSERT INTO org_model_catalog (org_id, canonical_model, provider, provider_model_id) VALUES ($1,'llama-3.3-70b','groq','llama-3.3-70b-versatile')`,
	} {
		if _, err := conn.Exec(ctx, q, org); err != nil {
			t.Fatal(err)
		}
	}

	if err := m.Migrate(27); err != nil {
		t.Fatal("to 27:", err)
	}
	type step struct {
		Pos      int
		Provider *string
		Model    string
		Weight   int
	}
	for _, alias := range []string{"fast", "later"} {
		var caps []string
		var strategy, desc, canonical string
		if err := conn.QueryRow(ctx, `SELECT capabilities, strategy, description, canonical_model FROM org_model_aliases WHERE org_id=$1 AND alias=$2`,
			org, alias).Scan(&caps, &strategy, &desc, &canonical); err != nil {
			t.Fatal(err)
		}
		if strategy != "ordered" || desc != "" || !reflect.DeepEqual(caps, []string{"chat", "vision", "tools", "json"}) {
			t.Fatalf("%s: strategy=%s desc=%q caps=%v", alias, strategy, desc, caps)
		}
		rows, _ := conn.Query(ctx, `SELECT position, provider, model, weight FROM org_model_alias_steps WHERE org_id=$1 AND alias=$2`, org, alias)
		var got []step
		for rows.Next() {
			var s step
			if err := rows.Scan(&s.Pos, &s.Provider, &s.Model, &s.Weight); err != nil {
				t.Fatal(err)
			}
			got = append(got, s)
		}
		rows.Close()
		if len(got) != 1 || got[0].Pos != 0 || got[0].Provider != nil || got[0].Model != canonical || got[0].Weight != 1 {
			t.Fatalf("%s steps %+v", alias, got)
		}
	}
	// The new request-log and catalog columns exist and are nullable.
	if _, err := conn.Exec(ctx, `INSERT INTO request_metadata (org_id, zer0_request_id, provider, model, status, alias, alias_step)
	                              VALUES ($1,'r0-mig27','groq','m','success','fast',0)`, org); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `UPDATE org_model_catalog SET supports_vision=false WHERE org_id=$1`, org); err != nil {
		t.Fatal(err)
	}

	if err := m.Migrate(26); err != nil {
		t.Fatal("down to 26:", err)
	}
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM org_model_aliases WHERE org_id=$1 AND canonical_model IN ('llama-3.3-70b','not-listed-yet')`, org).Scan(&n); err != nil || n != 2 {
		t.Fatalf("aliases after down: %d %v", n, err)
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_name='org_model_alias_steps'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("steps table after down: %d %v", n, err)
	}
	// And up again (idempotent re-apply on a migrated-down database).
	if err := m.Migrate(27); err != nil {
		t.Fatal("re-up:", err)
	}
}
