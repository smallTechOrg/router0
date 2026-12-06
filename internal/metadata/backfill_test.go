package metadata

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestBackfillRepricesUnpricedRowsOnce(t *testing.T) {
	db := testPool(t)
	ctx := context.Background()
	org, key, tok := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err := db.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1,$2)`, org, "bf-"+org); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(ctx, `DELETE FROM orgs WHERE id=$1`, org) })
	var uid string
	if err := db.QueryRow(ctx, `INSERT INTO users (email, password_hash, role, status) VALUES ($1,'x','user','active') RETURNING id::text`, "bf-"+org+"@x").Scan(&uid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(ctx, `DELETE FROM users WHERE id=$1`, uid) })
	if _, err := db.Exec(ctx, `INSERT INTO provider_keys (id, user_id, org_id, provider, label, ciphertext, nonce, status, monthly_budget_usd)
		VALUES ($1,$2,$3,'meshapi','mesh-a','\x00','\x00','active', 0.5)`, key, uid, org); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO service_tokens (id, org_id, name, token_prefix, token_hash) VALUES ($1,$2,'sales0-2026-12','p',$3)`, tok, org, "h-"+tok); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	ins := func(provider, model string, in, out int, cost float64, src any, status string) string {
		rid := "r0-" + strings.ReplaceAll(uuid.NewString(), "-", "")
		_, err := db.Exec(ctx, `INSERT INTO request_metadata (org_id, service_token_id, zer0_request_id, provider, model, provider_key_id,
			input_tokens, output_tokens, estimated_cost_usd, cost_usd, status, cost_source, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$9,$10,$11,$12)`, org, tok, rid, provider, model, key, in, out, cost, status, src, now.Add(-time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return rid
	}
	listed := ins("meshapi", "acme/listed", 1_000_000, 1_000_000, 0, nil, "success")                  // catalog: 3 + 6
	sonnet := ins("meshapi", "anthropic/claude-sonnet-5.5", 1_000_000, 0, 0, nil, "success")          // table: 2
	haikuLong := ins("anthropic", "claude-haiku-5-5", 200_000, 1000, 0, nil, "success")               // table, long tier
	reported := ins("meshapi", "anthropic/claude-sonnet-5.5", 1000, 1000, 0.5, "provider", "success") // untouched
	unknownOld := ins("meshapi", "acme/mystery", 10, 10, 0.02, nil, "success")                        // keeps old estimate
	unknownZero := ins("meshapi", "acme/mystery2", 10, 10, 0, nil, "success")                         // unknown
	failed := ins("none", "x", 0, 0, 0, nil, "error")                                                 // no tokens: untouched

	cat := func(_ context.Context, o, provider, model string) (float64, float64, bool) {
		return 3, 6, o == org && model == "acme/listed"
	}
	name := "test-" + org
	t.Cleanup(func() { _, _ = db.Exec(ctx, `DELETE FROM cost_backfills WHERE name LIKE $1`, "%"+org) })
	// Production runs with a one-connection pool (DB_MAX_CONNS=1): the backfill
	// must not need a second connection while its transaction is open.
	cfg := db.Config().Copy()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	catDB := func(c context.Context, o, provider, model string) (float64, float64, bool) {
		var n int // the catalog lookup goes through the same single-connection pool
		if err := one.QueryRow(c, `SELECT 1`).Scan(&n); err != nil {
			t.Errorf("catalog lookup: %v", err)
		}
		return cat(c, o, provider, model)
	}
	bctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	sum, err := backfill(bctx, one, name, true, catDB, now, org)
	if err != nil {
		t.Fatal(err)
	}
	check := func(rid string, wantCost float64, wantSrc string) {
		t.Helper()
		var c float64
		var s *string
		if err := db.QueryRow(ctx, `SELECT estimated_cost_usd::float8, cost_source FROM request_metadata WHERE zer0_request_id=$1`, rid).Scan(&c, &s); err != nil {
			t.Fatal(err)
		}
		got := ""
		if s != nil {
			got = *s
		}
		if math.Abs(c-wantCost) > 1e-7 || got != wantSrc {
			t.Errorf("%s: cost %v source %q, want %v %q", rid, c, got, wantCost, wantSrc)
		}
	}
	check(listed, 9, "catalog")
	check(sonnet, 2, "table")
	check(haikuLong, (200_000*0.50+1000*2.50)/1e6, "table")
	check(reported, 0.5, "provider")
	check(unknownOld, 0.02, "catalog")
	check(unknownZero, 0, "unknown")
	check(failed, 0, "")
	if sum.RowsChanged != 5 || len(sum.Unpriced) != 2 {
		t.Fatalf("summary: rows %d unpriced %d", sum.RowsChanged, len(sum.Unpriced))
	}
	b, a := sum.Before[org], sum.After[org]
	if math.Abs(b.MonthUSD-0.52) > 1e-7 || math.Abs(a.MonthUSD-(9+2+0.1025+0.5+0.02)) > 1e-6 {
		t.Fatalf("totals before %+v after %+v", b, a)
	}
	// Budgets use the corrected costs: the key's month spend was rebuilt and is over its $0.50 budget.
	var micro int64
	if err := db.QueryRow(ctx, `SELECT spend_micro_usd FROM provider_key_spend WHERE provider_key_id=$1`, key).Scan(&micro); err != nil {
		t.Fatal(err)
	}
	if micro != int64(math.Round((9+2+0.1025+0.5+0.02)*1e6)) || len(sum.OverBudget) == 0 {
		t.Fatalf("spend %d, over budget %v", micro, sum.OverBudget)
	}
	var status string
	if err := db.QueryRow(ctx, `SELECT status FROM cost_backfills WHERE name=$1`, name).Scan(&status); err != nil || status != "done" {
		t.Fatalf("record %q %v", status, err)
	}
	// Re-run: nothing left to change, no record.
	again, err := backfill(ctx, db, "reprice-"+org, false, cat, now, org)
	if err != nil || again != nil {
		t.Fatalf("re-run: %+v %v", again, err)
	}
	// A price appears later for an unknown model: the hourly re-price picks it up.
	cat2 := func(_ context.Context, o, provider, model string) (float64, float64, bool) {
		return 1000, 1000, o == org && model == "acme/mystery2"
	}
	later, err := backfill(ctx, db, "reprice2-"+org, false, cat2, now, org)
	if err != nil || later == nil || later.RowsChanged != 1 {
		t.Fatalf("later: %+v %v", later, err)
	}
	check(unknownZero, 0.02, "catalog")
}
