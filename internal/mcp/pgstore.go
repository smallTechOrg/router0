package mcp

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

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
	rows, err := s.catalog.List(ctx, orgID, q, catalog.KindChat, true)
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
		if !ok {
			i = len(out)
			idx[r.Canonical] = i
			out = append(out, ModelInfo{ID: r.Canonical})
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
	// every available chat row once for that.
	if len(aliases) == 0 {
		return out, nil
	}
	all, err := s.catalog.List(ctx, orgID, "", catalog.KindChat, true)
	if err != nil {
		return nil, err
	}
	provsOf := map[string][]string{}
	for _, r := range all {
		dup := false
		for _, p := range provsOf[r.Canonical] {
			dup = dup || p == r.Provider
		}
		if !dup {
			provsOf[r.Canonical] = append(provsOf[r.Canonical], r.Provider)
		}
	}
	for _, a := range aliases {
		if _, clash := idx[a.Alias]; clash || a.EmbeddingOnly() {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(a.Alias), strings.ToLower(q)) {
			continue
		}
		mi := ModelInfo{ID: a.Alias, Strategy: a.Strategy, Capabilities: a.Capabilities}
		seen := map[string]bool{}
		for _, st := range a.Steps {
			prov := st.Provider
			if prov == "" {
				prov = "any"
			}
			mi.Steps = append(mi.Steps, AliasStepInfo{Provider: prov, Model: st.Model, Weight: st.Weight})
			for _, p := range provsOf[st.Model] {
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

var usageGroupExpr = map[string]string{
	"model":    `COALESCE(rm.canonical_model, rm.model)`,
	"provider": `rm.provider`,
	"token":    `COALESCE(t.name, '(no token)')`,
}

// usageFrom is the shared FROM/WHERE of the usage queries: $1 org, $2 from, $3 to,
// $4 token name, $5 canonical model, $6 provider (” = no filter). The token join is
// pinned to the row's org, so a name can never match another org's token.
const usageFrom = `
		  FROM request_metadata rm
		  LEFT JOIN service_tokens t ON t.id = rm.service_token_id AND t.org_id = rm.org_id
		 WHERE rm.org_id = $1 AND rm.created_at >= $2 AND rm.created_at < $3
		   AND ($4 = '' OR t.name = $4)
		   AND ($5 = '' OR COALESCE(rm.canonical_model, rm.model) = $5)
		   AND ($6 = '' OR rm.provider = $6)`

const usageCols = `COUNT(*), COUNT(*) FILTER (WHERE rm.status = 'error'),
		       COALESCE(SUM(rm.input_tokens),0)::bigint, COALESCE(SUM(rm.output_tokens),0)::bigint,
		       COALESCE(SUM(rm.estimated_cost_usd),0)::float8`

func (s *PGStore) Usage(ctx context.Context, orgID string, from, to time.Time, groupBy string, f UsageFilter, limit int) (UsageResult, error) {
	expr, ok := usageGroupExpr[groupBy]
	if !ok {
		return UsageResult{}, userError("bad group_by")
	}
	// expr comes from the fixed map above, never from input.
	q := `SELECT ` + expr + ` AS k, ` + usageCols + usageFrom + `
		 GROUP BY k ORDER BY 6 DESC, 2 DESC, 1`
	rows, err := s.pool.Query(ctx, q, orgID, from, to, f.Token, f.Model, f.Provider)
	if err != nil {
		return UsageResult{}, err
	}
	defer rows.Close()
	var res UsageResult
	res.Total.Key = "total"
	for rows.Next() {
		var r UsageRow
		if err := rows.Scan(&r.Key, &r.Requests, &r.Errors, &r.InputTokens, &r.OutputTokens, &r.EstimatedCostUSD); err != nil {
			return UsageResult{}, err
		}
		res.Total.Requests += r.Requests
		res.Total.Errors += r.Errors
		res.Total.InputTokens += r.InputTokens
		res.Total.OutputTokens += r.OutputTokens
		res.Total.EstimatedCostUSD += r.EstimatedCostUSD
		if len(res.Rows) < limit {
			res.Rows = append(res.Rows, r)
		} else {
			res.Truncated = true
		}
	}
	return res, rows.Err()
}

func (s *PGStore) UsageSeries(ctx context.Context, orgID string, from, to time.Time, bucket string, f UsageFilter) ([]UsageBucket, error) {
	if bucket != "hour" && bucket != "day" {
		return nil, userError("bad bucket")
	}
	// bucket is one of the two literals checked above, never raw input.
	q := `SELECT date_trunc('` + bucket + `', rm.created_at AT TIME ZONE 'UTC') AS b, ` + usageCols + usageFrom + `
		 GROUP BY b ORDER BY b`
	rows, err := s.pool.Query(ctx, q, orgID, from, to, f.Token, f.Model, f.Provider)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageBucket
	for rows.Next() {
		var b UsageBucket
		if err := rows.Scan(&b.Start, &b.Requests, &b.Errors, &b.InputTokens, &b.OutputTokens, &b.EstimatedCostUSD); err != nil {
			return nil, err
		}
		b.Start = time.Date(b.Start.Year(), b.Start.Month(), b.Start.Day(), b.Start.Hour(), 0, 0, 0, time.UTC)
		out = append(out, b)
	}
	return out, rows.Err()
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

const latencyCols = `percentile_cont(ARRAY[0.5,0.9,0.95,0.99]) WITHIN GROUP (ORDER BY latency_ms) FILTER (WHERE %s)`

func toLatency(p []float64) *Latency {
	if len(p) != 4 {
		return nil
	}
	return &Latency{P50: int64(p[0] + 0.5), P90: int64(p[1] + 0.5), P95: int64(p[2] + 0.5), P99: int64(p[3] + 0.5)}
}

// Reliability reads request_metadata (one row per request) and request_attempts
// (one row per provider key tried or skipped), both filtered by org_id.
func (s *PGStore) Reliability(ctx context.Context, orgID string, from, to time.Time, limit int) (ReliabilityResult, error) {
	var res ReliabilityResult
	var lat []float64
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*), COUNT(*) FILTER (WHERE status = 'error'),
		       COUNT(*) FILTER (WHERE attempt_count > 1),
		       COUNT(*) FILTER (WHERE attempt_count > 1 AND status = 'success'),
		       COUNT(*) FILTER (WHERE attempt_count > 1 AND status = 'error'),
		       `+fmt.Sprintf(latencyCols, `status = 'success'`)+`
		  FROM request_metadata
		 WHERE org_id = $1 AND created_at >= $2 AND created_at < $3`, orgID, from, to).
		Scan(&res.Summary.Requests, &res.Summary.Errors, &res.Summary.FailoverRequests,
			&res.Summary.RecoveredByFailover, &res.Summary.FailedAfterFailover, &lat)
	if err != nil {
		return res, err
	}
	res.Summary.SuccessLatencyMs = toLatency(lat)

	rows, err := s.pool.Query(ctx, `
		SELECT COALESCE(error_code, '(none)'), COALESCE(http_status, 0)::int, COUNT(*)
		  FROM request_metadata
		 WHERE org_id = $1 AND created_at >= $2 AND created_at < $3 AND status = 'error'
		 GROUP BY 1, 2 ORDER BY 3 DESC, 1, 2 LIMIT $4`, orgID, from, to, limit+1)
	if err != nil {
		return res, err
	}
	for rows.Next() {
		var e FinalError
		if err := rows.Scan(&e.ErrorCode, &e.HTTPStatus, &e.Count); err != nil {
			rows.Close()
			return res, err
		}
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
		SELECT provider, COUNT(*) FILTER (WHERE outcome = 'success'), COUNT(*) FILTER (WHERE outcome = 'error'),
		       COUNT(*) FILTER (WHERE outcome = 'skipped'),
		       `+fmt.Sprintf(latencyCols, `outcome = 'success'`)+`
		  FROM request_attempts
		 WHERE org_id = $1 AND created_at >= $2 AND created_at < $3
		 GROUP BY provider ORDER BY COUNT(*) DESC, provider LIMIT $4`, orgID, from, to, limit+1)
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
		SELECT provider, outcome,
		       COALESCE(CASE WHEN outcome = 'skipped' THEN skip_reason ELSE error_class END, '(unknown)'), COUNT(*)
		  FROM request_attempts
		 WHERE org_id = $1 AND created_at >= $2 AND created_at < $3 AND outcome <> 'success'
		 GROUP BY 1, 2, 3 ORDER BY 4 DESC, 1, 2, 3 LIMIT $4`, orgID, from, to, limit+1)
	if err != nil {
		return res, err
	}
	defer rows.Close()
	for rows.Next() {
		var f AttemptFailure
		if err := rows.Scan(&f.Provider, &f.Outcome, &f.ErrorType, &f.Count); err != nil {
			return res, err
		}
		if len(res.Failures) < limit {
			res.Failures = append(res.Failures, f)
		} else {
			res.Truncated = true
		}
	}
	return res, rows.Err()
}
