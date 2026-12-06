package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zer0-router/zer0/internal/pricing"
)

// CostBackfillName versions the SMA-159 cost backfill. A new name re-runs it.
const CostBackfillName = "2026-12-sma159"

// CatalogPrice returns an org's catalog price (USD per million tokens) for a provider model.
type CatalogPrice func(ctx context.Context, orgID, provider, providerModelID string) (in, out float64, ok bool)

// BackfillPending reports whether the named backfill has not finished yet.
func BackfillPending(ctx context.Context, db *pgxpool.Pool, name string) (bool, error) {
	var status string
	err := db.QueryRow(ctx, `SELECT status FROM cost_backfills WHERE name = $1`, name).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return status != "done", nil
}

// OrgTotals are one org's successful-request cost totals.
type OrgTotals struct {
	AllTimeUSD float64 `json:"all_time_usd"`
	MonthUSD   float64 `json:"month_usd"`
}

// RepricedGroup is one (org, provider, model) group the backfill changed.
type RepricedGroup struct {
	OrgID     string  `json:"org_id"`
	Provider  string  `json:"provider"`
	Model     string  `json:"model"`
	Rows      int64   `json:"rows"`
	Source    string  `json:"source"`
	BeforeUSD float64 `json:"before_usd"`
	AfterUSD  float64 `json:"after_usd"`
}

// BackfillSummary is what a backfill changed (stored in cost_backfills.summary and logged).
type BackfillSummary struct {
	Name        string               `json:"name"`
	Month       string               `json:"month"`
	RowsChanged int64                `json:"rows_changed"`
	Before      map[string]OrgTotals `json:"before"`
	After       map[string]OrgTotals `json:"after"`
	Groups      []RepricedGroup      `json:"groups"`
	Unpriced    []RepricedGroup      `json:"unpriced"`
	OverBudget  []string             `json:"over_budget,omitempty"` // keys/tokens whose corrected month spend reached their budget
}

const totalsSQL = `
SELECT org_id::text,
       COALESCE(SUM(estimated_cost_usd), 0)::float8,
       COALESCE(SUM(estimated_cost_usd) FILTER (WHERE created_at >= $1), 0)::float8
  FROM request_metadata
 WHERE status = 'success' AND org_id IS NOT NULL AND ($2 = '' OR org_id::text = $2)
 GROUP BY org_id`

func orgTotals(ctx context.Context, q pgx.Tx, month time.Time, orgID string) (map[string]OrgTotals, error) {
	rows, err := q.Query(ctx, totalsSQL, month, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]OrgTotals{}
	for rows.Next() {
		var id string
		var t OrgTotals
		if err := rows.Scan(&id, &t.AllTimeUSD, &t.MonthUSD); err != nil {
			return nil, err
		}
		out[id] = t
	}
	return out, rows.Err()
}

// backfillTarget is a row that has tokens and no confirmed price: logged before
// cost_source existed (NULL), or priced "unknown". Provider-reported, catalog
// and table prices recorded since are never touched.
const backfillTarget = `(cost_source IS NULL OR cost_source = 'unknown') AND (input_tokens + output_tokens) > 0 AND org_id IS NOT NULL`

// Backfill re-prices every request-log row with tokens but no confirmed price
// using the corrected pricing (catalog listing price, else the built-in table;
// a provider-reported cost cannot be recovered for old rows). Rows with no
// price anywhere keep a non-zero old estimate (source catalog) or are marked
// unknown. Idempotent: a re-run only revisits rows still unknown. It records its
// summary in cost_backfills, then rebuilds this month's key and token spend
// counters so budgets use the corrected costs.
//
// always=false (the hourly re-price of stragglers, e.g. rows an old revision
// wrote during a rollout, or unknown rows whose price has since appeared)
// returns nil without writing a record when there is nothing to re-price.
func Backfill(ctx context.Context, db *pgxpool.Pool, name string, always bool, catalogPrice CatalogPrice, now time.Time) (*BackfillSummary, error) {
	return backfill(ctx, db, name, always, catalogPrice, now, "")
}

// backfill is Backfill limited to one org when orgID is set (tests run packages
// in parallel against one database).
func backfill(ctx context.Context, db *pgxpool.Pool, name string, always bool, catalogPrice CatalogPrice, now time.Time, orgID string) (*BackfillSummary, error) {
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	sum := &BackfillSummary{Name: name, Month: month.Format("2006-01"), Unpriced: []RepricedGroup{}, Groups: []RepricedGroup{}}
	type group struct {
		org, provider, model string
		rows, nullRows       int64
		last                 time.Time
		before               float64
		price                pricing.Price
		src                  pricing.Source
	}
	// Find and price the groups BEFORE opening the transaction: the catalog
	// lookup uses the pool, and production runs with one connection
	// (DB_MAX_CONNS=1), which the transaction would hold. The UPDATEs below
	// re-check the target condition, so rows changed in between are safe.
	rows, err := db.Query(ctx, `
SELECT org_id::text, provider, model, COUNT(*), COUNT(*) FILTER (WHERE cost_source IS NULL),
       MAX(created_at), COALESCE(SUM(estimated_cost_usd), 0)::float8
  FROM request_metadata WHERE `+backfillTarget+` AND ($1 = '' OR org_id::text = $1)
 GROUP BY 1, 2, 3 ORDER BY 1, 2, 3`, orgID)
	if err != nil {
		return nil, err
	}
	var groups []group
	for rows.Next() {
		var g group
		if err := rows.Scan(&g.org, &g.provider, &g.model, &g.rows, &g.nullRows, &g.last, &g.before); err != nil {
			rows.Close()
			return nil, err
		}
		groups = append(groups, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Price each group: catalog listing price, else the built-in table (dated
	// entries: the price in force at the group's latest request).
	todo := groups[:0]
	for _, g := range groups {
		if catalogPrice != nil {
			if in, out, ok := catalogPrice(ctx, g.org, g.provider, g.model); ok {
				g.price, g.src = pricing.Price{In: in, Out: out}, pricing.SourceCatalog
			}
		}
		if g.src == pricing.SourceNone {
			if tp, ok := pricing.Table(g.provider, g.model, g.last); ok {
				g.price, g.src = tp, pricing.SourceTable
			}
		}
		if g.src == pricing.SourceNone && g.nullRows == 0 {
			continue // still unknown and already marked: nothing would change
		}
		todo = append(todo, g)
	}
	groups = todo
	if len(groups) == 0 && !always {
		return nil, nil // nothing to re-price; no record
	}

	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after Commit
	// Same lock as the spend reconcile: no live spend write interleaves.
	if _, err := tx.Exec(ctx, spendLockSQL); err != nil {
		return nil, err
	}
	if sum.Before, err = orgTotals(ctx, tx, month, orgID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO cost_backfills (name) VALUES ($1)
		ON CONFLICT (name) DO UPDATE SET started_at = NOW(), status = 'running'`, name); err != nil {
		return nil, err
	}
	for _, g := range groups {
		p, src := g.price, g.src
		rg := RepricedGroup{OrgID: g.org, Provider: g.provider, Model: g.model, Rows: g.rows, BeforeUSD: g.before}
		var tag interface{ RowsAffected() int64 }
		if src == pricing.SourceNone {
			// No price anywhere: keep an old non-zero estimate, else mark unknown.
			ct, err := tx.Exec(ctx, `UPDATE request_metadata
   SET cost_source = CASE WHEN estimated_cost_usd > 0 THEN 'catalog' ELSE 'unknown' END
 WHERE org_id = $1::uuid AND provider = $2 AND model = $3 AND cost_source IS NULL AND (input_tokens + output_tokens) > 0`,
				g.org, g.provider, g.model)
			if err != nil {
				return nil, err
			}
			rg.Source, rg.AfterUSD = "unknown", g.before
			sum.Unpriced = append(sum.Unpriced, rg)
			tag = ct
		} else {
			ct, err := tx.Exec(ctx, `UPDATE request_metadata SET
   estimated_cost_usd = (CASE WHEN $4::int > 0 AND input_tokens > $4::int
                              THEN input_tokens * $7::float8 + output_tokens * $8::float8
                              ELSE input_tokens * $5::float8 + output_tokens * $6::float8 END) / 1000000.0,
   cost_usd = (CASE WHEN $4::int > 0 AND input_tokens > $4::int
                    THEN input_tokens * $7::float8 + output_tokens * $8::float8
                    ELSE input_tokens * $5::float8 + output_tokens * $6::float8 END) / 1000000.0,
   cost_source = $9
 WHERE org_id = $1::uuid AND provider = $2 AND model = $3 AND `+backfillTarget,
				g.org, g.provider, g.model, p.LongThreshold, p.In, p.Out, p.LongIn, p.LongOut, string(src))
			if err != nil {
				return nil, err
			}
			rg.Source = string(src)
			if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(estimated_cost_usd), 0)::float8 FROM request_metadata
 WHERE org_id = $1::uuid AND provider = $2 AND model = $3 AND cost_source = $4 AND created_at <= $5`,
				g.org, g.provider, g.model, string(src), g.last).Scan(&rg.AfterUSD); err != nil {
				return nil, err
			}
			sum.Groups = append(sum.Groups, rg)
			tag = ct
		}
		sum.RowsChanged += tag.RowsAffected()
	}
	if sum.After, err = orgTotals(ctx, tx, month, orgID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	// Budgets: rebuild this month's counters from the corrected log.
	if _, err := Reconcile(ctx, db, now, orgID); err != nil {
		slog.Warn("cost backfill: spend reconcile failed (the hourly reconcile retries)", "error", err)
	}
	sum.OverBudget = overBudget(ctx, db, month)
	sort.Slice(sum.Groups, func(i, j int) bool { return sum.Groups[i].AfterUSD > sum.Groups[j].AfterUSD })
	b, _ := json.Marshal(sum)
	if _, err := db.Exec(ctx, `UPDATE cost_backfills SET finished_at = NOW(), status = 'done', rows_changed = $2, summary = $3 WHERE name = $1`,
		name, sum.RowsChanged, b); err != nil {
		return sum, err
	}
	for org, before := range sum.Before {
		after := sum.After[org]
		slog.Info("cost backfill: org totals", "backfill", name, "org_id", org,
			"all_time_before_usd", before.AllTimeUSD, "all_time_after_usd", after.AllTimeUSD,
			"month", sum.Month, "month_before_usd", before.MonthUSD, "month_after_usd", after.MonthUSD)
	}
	for _, g := range sum.Groups {
		slog.Info("cost backfill: repriced", "backfill", name, "org_id", g.OrgID, "provider", g.Provider, "model", g.Model,
			"rows", g.Rows, "source", g.Source, "before_usd", g.BeforeUSD, "after_usd", g.AfterUSD)
	}
	for _, g := range sum.Unpriced {
		slog.Warn("cost backfill: no price found", "backfill", name, "org_id", g.OrgID, "provider", g.Provider, "model", g.Model, "rows", g.Rows)
	}
	for _, o := range sum.OverBudget {
		slog.Warn("cost backfill: corrected month spend reached a budget", "backfill", name, "target", o)
	}
	slog.Info("cost backfill: done", "backfill", name, "rows_changed", sum.RowsChanged, "groups", len(sum.Groups), "unpriced_groups", len(sum.Unpriced))
	return sum, nil
}

// MarkBackfillSkipped records why a backfill did not run (it is retried at the next start).
func MarkBackfillSkipped(ctx context.Context, db *pgxpool.Pool, name, reason string) {
	b, _ := json.Marshal(map[string]string{"skipped": reason})
	if _, err := db.Exec(ctx, `INSERT INTO cost_backfills (name, status, summary) VALUES ($1, 'partial', $2)
		ON CONFLICT (name) DO UPDATE SET status = 'partial', summary = EXCLUDED.summary, finished_at = NOW()`, name, b); err != nil {
		slog.Warn("cost backfill: could not record skip", "error", err)
	}
}

// overBudget lists provider keys and service tokens whose month spend reached a set budget.
func overBudget(ctx context.Context, db *pgxpool.Pool, month time.Time) []string {
	var out []string
	rows, err := db.Query(ctx, `
SELECT 'key ' || k.provider || '/' || k.label || ' (org ' || k.org_id::text || ')', sp.spend_micro_usd / 1e6, k.monthly_budget_usd::float8
  FROM provider_keys k JOIN provider_key_spend sp ON sp.provider_key_id = k.id AND sp.month = $1::date
 WHERE k.monthly_budget_usd IS NOT NULL AND sp.spend_micro_usd / 1e6 >= k.monthly_budget_usd AND k.status <> 'disabled'
UNION ALL
SELECT 'token ' || t.name || ' (org ' || t.org_id::text || ')', sp.spend_micro_usd / 1e6, t.monthly_budget_usd::float8
  FROM service_tokens t JOIN service_token_spend sp ON sp.service_token_id = t.id AND sp.month = $1::date
 WHERE t.monthly_budget_usd IS NOT NULL AND sp.spend_micro_usd / 1e6 >= t.monthly_budget_usd AND t.revoked_at IS NULL`, month.Format("2006-01-02"))
	if err != nil {
		slog.Warn("cost backfill: budget check failed", "error", err)
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var who string
		var spend, budget float64
		if rows.Scan(&who, &spend, &budget) == nil {
			out = append(out, fmt.Sprintf("%s: $%.4f of $%.4f", who, spend, budget))
		}
	}
	return out
}
