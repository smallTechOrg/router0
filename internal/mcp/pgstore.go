package mcp

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zer0-router/zer0/internal/analytics"
	"github.com/zer0-router/zer0/internal/catalog"
	"github.com/zer0-router/zer0/internal/keys"
)

// PGStore is the Postgres-backed Store. It reuses the catalog and key
// repositories and only ever runs SELECTs.
type PGStore struct {
	pool    *pgxpool.Pool
	catalog *catalog.Repository
	keys    *keys.Repository
}

func NewPGStore(pool *pgxpool.Pool, c *catalog.Repository, k *keys.Repository) *PGStore {
	return &PGStore{pool: pool, catalog: c, keys: k}
}

func (s *PGStore) Models(ctx context.Context, orgID, q string) ([]ModelInfo, error) {
	rows, err := s.catalog.Servable(ctx, orgID, q, "")
	if err != nil {
		return nil, err
	}
	aliases, err := s.catalog.ListAliases(ctx, orgID)
	if err != nil {
		return nil, err
	}
	idx := map[string]int{}
	var out []ModelInfo
	for _, r := range rows {
		i, ok := idx[r.Canonical]
		if !ok { // chat rows come first: a name that is both is listed as chat
			i = len(out)
			idx[r.Canonical] = i
			out = append(out, ModelInfo{ID: r.Canonical, Kind: r.Kind})
		}
		if out[i].Kind != r.Kind {
			continue
		}
		dup := false
		for _, p := range out[i].Providers {
			dup = dup || p == r.Provider
		}
		if !dup {
			out[i].Providers = append(out[i].Providers, r.Provider)
		}
	}
	// Aliases with at least one servable step. q filters by alias name, so the
	// catalog rows (filtered by q) cannot tell which steps are servable: load
	// every servable row once for that.
	if len(aliases) == 0 {
		return out, nil
	}
	all, err := s.catalog.Servable(ctx, orgID, "", "")
	if err != nil {
		return nil, err
	}
	provsOf := map[[2]string][]string{} // (kind, canonical) -> providers
	for _, r := range all {
		k := [2]string{r.Kind, r.Canonical}
		dup := false
		for _, p := range provsOf[k] {
			dup = dup || p == r.Provider
		}
		if !dup {
			provsOf[k] = append(provsOf[k], r.Provider)
		}
	}
	for _, a := range aliases {
		if _, clash := idx[a.Alias]; clash {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(a.Alias), strings.ToLower(q)) {
			continue
		}
		mi := ModelInfo{ID: a.Alias, Kind: a.Kind(), Strategy: a.Strategy, Capabilities: a.Capabilities}
		seen := map[string]bool{}
		for _, st := range a.Steps {
			prov := st.Provider
			if prov == "" {
				prov = "any"
			}
			mi.Steps = append(mi.Steps, AliasStepInfo{Provider: prov, Model: st.Model, Weight: st.Weight})
			for _, p := range provsOf[[2]string{mi.Kind, st.Model}] {
				if st.Provider != "" && p != st.Provider {
					continue
				}
				if mi.AliasOf == "" {
					mi.AliasOf = st.Model
				}
				if !seen[p] {
					seen[p] = true
					mi.Providers = append(mi.Providers, p)
				}
			}
		}
		if mi.AliasOf == "" {
			continue // no step is servable now
		}
		out = append(out, mi)
	}
	return out, nil
}

func (s *PGStore) Keys(ctx context.Context, orgID string) ([]KeyInfo, error) {
	ks, err := s.keys.ListByOrg(ctx, orgID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(ks))
	for i, k := range ks {
		ids[i] = k.ID
	}
	usage, err := keys.LoadUsage(ctx, s.pool, ids)
	if err != nil {
		return nil, err
	}
	out := make([]KeyInfo, 0, len(ks))
	for _, k := range ks {
		u := usage[k.ID]
		ki := KeyInfo{ID: k.ID, Provider: k.Provider, Label: k.Label, Status: k.Status,
			MonthSpendUSD: float64(u.MonthSpendMicroUSD) / 1e6, MonthlyBudgetUSD: k.MonthlyBudgetUSD}
		if b := u.Balance; b != nil {
			ki.BalanceStatus, ki.RemainingUSD, ki.LimitUSD = b.Status, b.RemainingUSD, b.LimitUSD
			if !b.PolledAt.IsZero() {
				ki.BalancePolledAt = b.PolledAt.UTC().Format(time.RFC3339)
			}
		}
		out = append(out, ki)
	}
	return out, nil
}

func (s *PGStore) filter(orgID string, from, to time.Time, f UsageFilter) analytics.Filter {
	return analytics.Filter{OrgID: orgID, From: from, To: to, TokenName: f.Token, Model: f.Model, Provider: f.Provider, Alias: f.Alias, Kind: f.Kind}
}

func usageRow(st analytics.Stats) UsageRow {
	return UsageRow{Key: st.Key, Requests: st.Requests, Errors: st.Errors, InputTokens: st.InputTokens, OutputTokens: st.OutputTokens,
		EstimatedCostUSD: st.EstimatedCostUSD, UnpricedRequests: st.UnpricedRequests}
}

// Usage groups by "model", "token" (service-token name), "provider", "alias" or "kind"
// with the dashboard's analytics query.
func (s *PGStore) Usage(ctx context.Context, orgID string, from, to time.Time, groupBy string, f UsageFilter, limit int) (UsageResult, error) {
	if groupBy != "model" && groupBy != "token" && groupBy != "provider" && groupBy != "alias" && groupBy != "kind" {
		return UsageResult{}, userError("bad group_by")
	}
	flt := s.filter(orgID, from, to, f)
	rows, _, err := analytics.Breakdown(ctx, s.pool, flt, groupBy, 0)
	if err != nil {
		return UsageResult{}, err
	}
	tot, err := analytics.Totals(ctx, s.pool, flt)
	if err != nil {
		return UsageResult{}, err
	}
	res := UsageResult{Count: len(rows), Truncated: len(rows) > limit, Totals: usageRow(tot)}
	res.Totals.Key = "total"
	if res.Truncated {
		rows = rows[:limit]
	}
	for _, r := range rows {
		res.Rows = append(res.Rows, usageRow(r))
	}
	return res, nil
}

func (s *PGStore) UsageSeries(ctx context.Context, orgID string, from, to time.Time, bucket string, f UsageFilter) ([]UsageBucket, error) {
	if bucket != "hour" && bucket != "day" {
		return nil, userError("bad bucket")
	}
	pts, err := analytics.Series(ctx, s.pool, s.filter(orgID, from, to, f), bucket, "")
	if err != nil {
		return nil, err
	}
	out := make([]UsageBucket, 0, len(pts))
	for _, p := range pts {
		out = append(out, UsageBucket{Start: p.Start, UsageRow: UsageRow{Requests: p.Requests, Errors: p.Errors, InputTokens: p.InputTokens,
			OutputTokens: p.OutputTokens, EstimatedCostUSD: p.EstimatedCostUSD, UnpricedRequests: p.UnpricedRequests}})
	}
	return out, nil
}

// Latency returns latency and time-to-first-token percentiles per group
// ("model_provider" default, "model", "provider", "token", "alias").
func (s *PGStore) Latency(ctx context.Context, orgID string, from, to time.Time, groupBy string, f UsageFilter, limit int) ([]analytics.Stats, bool, error) {
	if !analytics.ValidGroup(groupBy) {
		return nil, false, userError("bad group_by")
	}
	return analytics.Breakdown(ctx, s.pool, s.filter(orgID, from, to, f), groupBy, limit)
}

// TokenIDs maps each service-token name in the org to the id of its token (the live
// one, else the most recently created), for links to the token's analytics page.
func (s *PGStore) TokenIDs(ctx context.Context, orgID string) (map[string]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT ON (name) name, id::text FROM service_tokens
		 WHERE org_id = $1 ORDER BY name, (revoked_at IS NULL) DESC, created_at DESC`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, id string
		if err := rows.Scan(&name, &id); err != nil {
			return nil, err
		}
		out[name] = id
	}
	return out, rows.Err()
}

// MatchedTokens lists the service-token names a token filter matches.
func (s *PGStore) MatchedTokens(ctx context.Context, orgID, name string) ([]string, error) {
	return analytics.MatchedTokens(ctx, s.pool, orgID, name)
}

func (s *PGStore) KeyBurn(ctx context.Context, orgID string, from, to time.Time) (map[string]KeyBurn, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT provider_key_id::text, COALESCE(SUM(estimated_cost_usd),0)::float8, MIN(created_at)
		  FROM request_metadata
		 WHERE org_id = $1 AND created_at >= $2 AND created_at < $3
		   AND provider_key_id IS NOT NULL AND status = 'success'
		 GROUP BY provider_key_id`, orgID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]KeyBurn{}
	for rows.Next() {
		var id string
		var b KeyBurn
		if err := rows.Scan(&id, &b.CostUSD, &b.First); err != nil {
			return nil, err
		}
		out[id] = b
	}
	return out, rows.Err()
}

const latencyCols = `percentile_cont(ARRAY[0.5,0.9,0.95,0.99]) WITHIN GROUP (ORDER BY %[2]slatency_ms) FILTER (WHERE %[1]s)`

func toLatency(p []float64) *Latency {
	if len(p) != 4 {
		return nil
	}
	return &Latency{P50: int64(p[0] + 0.5), P90: int64(p[1] + 0.5), P95: int64(p[2] + 0.5), P99: int64(p[3] + 0.5)}
}

// attemptsFrom joins attempts to their request (for the request filters) and token.
const attemptsFrom = `
		  FROM request_attempts ra
		  JOIN request_metadata rm ON rm.zer0_request_id = ra.zer0_request_id AND rm.org_id = ra.org_id
		  LEFT JOIN service_tokens t ON t.id = rm.service_token_id AND t.org_id = rm.org_id`

// Reliability reads request_metadata (one row per request) and request_attempts
// (one row per provider key tried or skipped), both filtered by org_id.
func (s *PGStore) Reliability(ctx context.Context, orgID string, from, to time.Time, f UsageFilter, limit int) (ReliabilityResult, error) {
	res := ReliabilityResult{Total: map[string]int{"final_errors": 0, "providers": 0, "attempt_failures": 0, "models": 0, "attempt_details": 0}}
	var lat []float64
	flt := s.filter(orgID, from, to, f)
	// Attempt-level lists filter the attempt's provider, not the serving one.
	reqFlt := flt
	reqFlt.Provider = ""
	w, args := flt.Where()
	rw, rargs := reqFlt.Where()
	pArg := ""
	if f.Provider != "" {
		rargs = append(rargs, f.Provider)
		pArg = fmt.Sprintf(" AND ra.provider = $%d", len(rargs))
	}
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*), COUNT(*) FILTER (WHERE rm.status = 'error'),
		       COUNT(*) FILTER (WHERE rm.attempt_count > 1),
		       COUNT(*) FILTER (WHERE rm.attempt_count > 1 AND rm.status = 'success'),
		       COUNT(*) FILTER (WHERE rm.attempt_count > 1 AND rm.status = 'error'),
		       `+fmt.Sprintf(latencyCols, `rm.status = 'success'`, "rm.")+analytics.FromClause+w, args...).
		Scan(&res.Summary.Requests, &res.Summary.Errors, &res.Summary.FailoverRequests,
			&res.Summary.RecoveredByFailover, &res.Summary.FailedAfterFailover, &lat)
	if err != nil {
		return res, err
	}
	res.Summary.SuccessLatencyMs = toLatency(lat)

	rows, err := s.pool.Query(ctx, `
		SELECT COALESCE(rm.error_code, '(none)'), COALESCE(rm.http_status, 0)::int, COUNT(*)`+analytics.FromClause+w+` AND rm.status = 'error'
		 GROUP BY 1, 2 ORDER BY 3 DESC, 1, 2`, args...)
	if err != nil {
		return res, err
	}
	for rows.Next() {
		var e FinalError
		if err := rows.Scan(&e.ErrorCode, &e.HTTPStatus, &e.Count); err != nil {
			rows.Close()
			return res, err
		}
		res.Total["final_errors"]++
		if len(res.FinalErrors) < limit {
			res.FinalErrors = append(res.FinalErrors, e)
		} else {
			res.Truncated = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}

	rows, err = s.pool.Query(ctx, `
		SELECT ra.provider, COUNT(*) FILTER (WHERE ra.outcome = 'success'), COUNT(*) FILTER (WHERE ra.outcome = 'error'),
		       COUNT(*) FILTER (WHERE ra.outcome = 'skipped'),
		       `+fmt.Sprintf(latencyCols, `ra.outcome = 'success'`, "ra.")+attemptsFrom+rw+pArg+`
		 GROUP BY ra.provider ORDER BY COUNT(*) DESC, ra.provider`, rargs...)
	if err != nil {
		return res, err
	}
	for rows.Next() {
		var p ProviderReliability
		var l []float64
		if err := rows.Scan(&p.Provider, &p.AttemptsOK, &p.AttemptsError, &p.AttemptsSkipped, &l); err != nil {
			rows.Close()
			return res, err
		}
		p.SuccessLatencyMs = toLatency(l)
		res.Total["providers"]++
		if len(res.Providers) < limit {
			res.Providers = append(res.Providers, p)
		} else {
			res.Truncated = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}

	rows, err = s.pool.Query(ctx, `
		SELECT ra.provider, ra.outcome,
		       COALESCE(CASE WHEN ra.outcome = 'skipped' THEN ra.skip_reason ELSE ra.error_class END, '(unknown)'), COUNT(*)`+
		attemptsFrom+rw+pArg+` AND ra.outcome <> 'success'
		 GROUP BY 1, 2, 3 ORDER BY 4 DESC, 1, 2, 3`, rargs...)
	if err != nil {
		return res, err
	}
	defer rows.Close()
	for rows.Next() {
		var f AttemptFailure
		if err := rows.Scan(&f.Provider, &f.Outcome, &f.ErrorType, &f.Count); err != nil {
			return res, err
		}
		res.Total["attempt_failures"]++
		if len(res.Failures) < limit {
			res.Failures = append(res.Failures, f)
		} else {
			res.Truncated = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}
	// Per model and provider: which failed most (final errors of requests the
	// model served or was asked for) and the upstream attempt failures in detail.
	models, _, err := analytics.Breakdown(ctx, s.pool, flt, "model_provider", 0)
	if err != nil {
		return res, err
	}
	sort.SliceStable(models, func(i, j int) bool { return models[i].Errors > models[j].Errors })
	for _, m := range models {
		if m.Errors == 0 {
			continue
		}
		res.Total["models"]++
		if len(res.Models) >= limit {
			res.Truncated = true
			continue
		}
		res.Models = append(res.Models, ModelReliability{Model: m.Key, Requests: m.Requests, Errors: m.Errors, ErrorRate: m.ErrorRate})
	}
	fails, _, err := analytics.Failures(ctx, s.pool, flt, 0)
	if err != nil {
		return res, err
	}
	res.Total["attempt_details"] = len(fails)
	if len(fails) > limit {
		fails = fails[:limit]
		res.Truncated = true
	}
	res.AttemptDetails = fails
	return res, nil
}
