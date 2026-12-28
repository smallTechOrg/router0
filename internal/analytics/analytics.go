// Package analytics holds the request-log queries behind the dashboard's
// Analytics page and the MCP usage, reliability and latency tools, so both
// answer from the same SQL. Every query is scoped to one org.
package analytics

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Querier is satisfied by *pgxpool.Pool and pgx.Tx.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Filter narrows a query. OrgID, From and To are required; empty fields do not filter.
type Filter struct {
	OrgID    string
	From, To time.Time // [From, To)
	TokenID  string    // service token id (dashboard)
	// TokenName matches a service token by name: the exact name, or every token
	// named "<TokenName>-…" (so "sales0" matches "sales0-2026-12").
	TokenName string
	Model     string // canonical model
	Provider  string // serving provider (attempt provider for attempt queries)
	Alias     string // requested alias
	Kind      string // request kind: chat | embedding | search
}

// ErrBadGroup is returned for an unknown group_by.
var ErrBadGroup = errors.New("analytics: unknown group")

// Where returns the WHERE clause (with leading " WHERE") over request_metadata
// rm joined to service_tokens t (see FromClause), and its arguments.
func (f Filter) Where() (string, []any) { return f.where() }

// FromClause is the FROM of every request-log query: request_metadata rm and its
// service token t (pinned to the row's org, so a name never matches another org's token).
const FromClause = from

func (f Filter) where() (string, []any) {
	args := []any{f.OrgID, f.From, f.To}
	conds := []string{"rm.org_id = $1::uuid", "rm.created_at >= $2", "rm.created_at < $3"}
	add := func(cond string, v any) {
		args = append(args, v)
		conds = append(conds, strings.ReplaceAll(cond, "$N", "$"+strconv.Itoa(len(args))))
	}
	if f.TokenID != "" {
		add("rm.service_token_id = $N::uuid", f.TokenID)
	}
	if f.TokenName != "" {
		add("(t.name = $N OR left(t.name, length($N) + 1) = $N || '-')", f.TokenName)
	}
	if f.Model != "" {
		add("COALESCE(rm.canonical_model, rm.model) = $N", f.Model)
	}
	if f.Provider != "" {
		add("rm.provider = $N", f.Provider)
	}
	if f.Alias != "" {
		add("rm.alias = $N", strings.ToLower(strings.TrimSpace(f.Alias)))
	}
	if f.Kind != "" {
		add("rm.kind = $N", f.Kind)
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

const from = `
  FROM request_metadata rm
  LEFT JOIN service_tokens t ON t.id = rm.service_token_id AND t.org_id = rm.org_id`

// groupExpr maps a group name to its SQL key. Never built from input.
var groupExpr = map[string]string{
	"model":          `COALESCE(rm.canonical_model, rm.model)`,
	"provider":       `rm.provider`,
	"token":          `COALESCE(t.name, '(no token)')`,
	"alias":          `COALESCE(rm.alias, '(no alias)')`,
	"kind":           `rm.kind`,
	"model_provider": `COALESCE(rm.canonical_model, rm.model) || ' @ ' || rm.provider`,
}

// ValidGroup reports whether g is a known group_by.
func ValidGroup(g string) bool { _, ok := groupExpr[g]; return ok }

// Percentiles are milliseconds; nil when there is no sample.
type Percentiles struct {
	P50 *int64 `json:"p50"`
	P95 *int64 `json:"p95"`
}

// Stats are aggregate request-log figures for a filter or a group.
type Stats struct {
	Key              string  `json:"key,omitempty"`
	Requests         int64   `json:"requests"`
	Errors           int64   `json:"errors"`
	ErrorRate        float64 `json:"error_rate"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	EstimatedCostUSD float64 `json:"estimated_cost_usd"`
	// UnpricedRequests had tokens but no price (cost_source unknown); their cost is
	// missing from estimated_cost_usd, not zero.
	UnpricedRequests int64       `json:"unpriced_requests"`
	FailoverRequests int64       `json:"failover_requests"`
	Recovered        int64       `json:"recovered_by_failover"`
	LatencyMs        Percentiles `json:"latency_ms"` // end-to-end, successful requests
	TTFTMs           Percentiles `json:"ttft_ms"`    // streamed successful requests
	StreamedRequests int64       `json:"streamed_requests"`
}

const statsCols = `COUNT(*), COUNT(*) FILTER (WHERE rm.status = 'error'),
       COALESCE(SUM(rm.input_tokens), 0)::bigint, COALESCE(SUM(rm.output_tokens), 0)::bigint,
       COALESCE(SUM(rm.estimated_cost_usd) FILTER (WHERE rm.status = 'success'), 0)::float8,
       COUNT(*) FILTER (WHERE rm.cost_source = 'unknown'),
       COUNT(*) FILTER (WHERE rm.attempt_count > 1),
       COUNT(*) FILTER (WHERE rm.attempt_count > 1 AND rm.status = 'success'),
       percentile_cont(0.5)  WITHIN GROUP (ORDER BY rm.latency_ms) FILTER (WHERE rm.status = 'success'),
       percentile_cont(0.95) WITHIN GROUP (ORDER BY rm.latency_ms) FILTER (WHERE rm.status = 'success'),
       percentile_cont(0.5)  WITHIN GROUP (ORDER BY rm.ttft_ms) FILTER (WHERE rm.status = 'success' AND rm.ttft_ms IS NOT NULL),
       percentile_cont(0.95) WITHIN GROUP (ORDER BY rm.ttft_ms) FILTER (WHERE rm.status = 'success' AND rm.ttft_ms IS NOT NULL),
       COUNT(*) FILTER (WHERE rm.stream)`

func ms(v *float64) *int64 {
	if v == nil {
		return nil
	}
	r := int64(*v + 0.5)
	return &r
}

func scanStats(row interface{ Scan(...any) error }, key *string, s *Stats) error {
	var p50, p95, t50, t95 *float64
	dst := []any{&s.Requests, &s.Errors, &s.InputTokens, &s.OutputTokens, &s.EstimatedCostUSD, &s.UnpricedRequests,
		&s.FailoverRequests, &s.Recovered, &p50, &p95, &t50, &t95, &s.StreamedRequests}
	if key != nil {
		dst = append([]any{key}, dst...)
	}
	if err := row.Scan(dst...); err != nil {
		return err
	}
	s.LatencyMs = Percentiles{P50: ms(p50), P95: ms(p95)}
	s.TTFTMs = Percentiles{P50: ms(t50), P95: ms(t95)}
	if s.Requests > 0 {
		s.ErrorRate = float64(int64(float64(s.Errors)/float64(s.Requests)*10000+0.5)) / 10000
	}
	return nil
}

// Totals aggregates the whole filter.
func Totals(ctx context.Context, db Querier, f Filter) (Stats, error) {
	w, args := f.where()
	var s Stats
	err := scanStats(db.QueryRow(ctx, `SELECT `+statsCols+from+w, args...), nil, &s)
	return s, err
}

// Breakdown aggregates per group ("model", "provider", "token", "alias",
// "kind" or "model_provider"), most expensive first, then most requests. limit <= 0 = all.
func Breakdown(ctx context.Context, db Querier, f Filter, group string, limit int) ([]Stats, bool, error) {
	expr, ok := groupExpr[group]
	if !ok {
		return nil, false, ErrBadGroup
	}
	w, args := f.where()
	rows, err := db.Query(ctx, `SELECT `+expr+` AS k, `+statsCols+from+w+` GROUP BY k ORDER BY 6 DESC, 2 DESC, 1`, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := []Stats{}
	truncated := false
	for rows.Next() {
		var s Stats
		if err := scanStats(rows, &s.Key, &s); err != nil {
			return nil, false, err
		}
		if limit > 0 && len(out) >= limit {
			truncated = true
			continue
		}
		out = append(out, s)
	}
	return out, truncated, rows.Err()
}

// Point is one time bucket (optionally for one group key).
type Point struct {
	Start            time.Time `json:"start"`
	Key              string    `json:"key,omitempty"`
	Requests         int64     `json:"requests"`
	Errors           int64     `json:"errors"`
	InputTokens      int64     `json:"input_tokens"`
	OutputTokens     int64     `json:"output_tokens"`
	EstimatedCostUSD float64   `json:"estimated_cost_usd"`
	UnpricedRequests int64     `json:"unpriced_requests"`
	FailoverRequests int64     `json:"failover_requests"`
}

// Series buckets the filter by UTC "hour" or "day", per group when group != ""
// (only non-empty buckets; callers zero-fill).
func Series(ctx context.Context, db Querier, f Filter, bucket, group string) ([]Point, error) {
	if bucket != "hour" && bucket != "day" {
		return nil, errors.New("analytics: bucket must be hour or day")
	}
	key := `''`
	if group != "" {
		expr, ok := groupExpr[group]
		if !ok {
			return nil, ErrBadGroup
		}
		key = expr
	}
	w, args := f.where()
	q := `SELECT date_trunc('` + bucket + `', rm.created_at AT TIME ZONE 'UTC') AS b, ` + key + ` AS k,
       COUNT(*), COUNT(*) FILTER (WHERE rm.status = 'error'),
       COALESCE(SUM(rm.input_tokens), 0)::bigint, COALESCE(SUM(rm.output_tokens), 0)::bigint,
       COALESCE(SUM(rm.estimated_cost_usd) FILTER (WHERE rm.status = 'success'), 0)::float8,
       COUNT(*) FILTER (WHERE rm.cost_source = 'unknown'), COUNT(*) FILTER (WHERE rm.attempt_count > 1)` +
		from + w + ` GROUP BY b, k ORDER BY b, k`
	rows, err := db.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Point
	for rows.Next() {
		var p Point
		if err := rows.Scan(&p.Start, &p.Key, &p.Requests, &p.Errors, &p.InputTokens, &p.OutputTokens,
			&p.EstimatedCostUSD, &p.UnpricedRequests, &p.FailoverRequests); err != nil {
			return nil, err
		}
		p.Start = time.Date(p.Start.Year(), p.Start.Month(), p.Start.Day(), p.Start.Hour(), 0, 0, 0, time.UTC)
		out = append(out, p)
	}
	return out, rows.Err()
}

// Fill returns one point per bucket in [from, to), oldest first, zero-filled
// (ungrouped points only).
func Fill(got []Point, from, to time.Time, bucket string) []Point {
	step := 24 * time.Hour
	if bucket == "hour" {
		step = time.Hour
	}
	idx := make(map[int64]Point, len(got))
	for _, p := range got {
		idx[p.Start.UTC().Truncate(step).Unix()] = p
	}
	out := []Point{}
	for t := from.UTC().Truncate(step); t.Before(to); t = t.Add(step) {
		p := idx[t.Unix()]
		p.Start = t
		out = append(out, p)
	}
	return out
}

// Failure is a group of failed or skipped upstream attempts.
type Failure struct {
	Provider          string  `json:"provider"`
	Model             string  `json:"model"`      // provider model id the attempt used
	Outcome           string  `json:"outcome"`    // error | skipped
	ErrorType         string  `json:"error_type"` // error class, or the skip reason
	HTTPStatus        *int    `json:"http_status"`
	ProviderErrorCode *string `json:"provider_error_code"`
	// ErrorMessage is the provider's message on the group's most recent
	// attempt that recorded one (sanitised, <= 500 bytes); null = none stored.
	ErrorMessage *string   `json:"error_message"`
	Count        int64     `json:"count"`
	Requests     int64     `json:"requests"`  // distinct requests affected
	Recovered    int64     `json:"recovered"` // of those, served by a later attempt
	LastAt       time.Time `json:"last_at"`
}

// Failures groups failed and skipped attempts (request_attempts) of the
// filter's requests by provider, model, outcome, error type, HTTP status and
// provider error code, most frequent first. Provider filters the attempt's
// provider; the other fields filter the request.
func Failures(ctx context.Context, db Querier, f Filter, limit int) ([]Failure, bool, error) {
	prov := f.Provider
	f.Provider = ""
	w, args := f.where()
	if prov != "" {
		args = append(args, prov)
		w += " AND ra.provider = $" + strconv.Itoa(len(args))
	}
	rows, err := db.Query(ctx, `
SELECT ra.provider, ra.model, ra.outcome,
       COALESCE(CASE WHEN ra.outcome = 'skipped' THEN ra.skip_reason ELSE ra.error_class END, '(unknown)'),
       ra.http_status::int, ra.provider_error_code,
       (ARRAY_AGG(ra.error_message ORDER BY ra.created_at DESC) FILTER (WHERE ra.error_message IS NOT NULL))[1],
       COUNT(*), COUNT(DISTINCT rm.zer0_request_id),
       COUNT(DISTINCT rm.zer0_request_id) FILTER (WHERE rm.status = 'success'),
       MAX(ra.created_at)
  FROM request_attempts ra
  JOIN request_metadata rm ON rm.zer0_request_id = ra.zer0_request_id AND rm.org_id = ra.org_id
  LEFT JOIN service_tokens t ON t.id = rm.service_token_id AND t.org_id = rm.org_id`+w+` AND ra.outcome <> 'success'
 GROUP BY 1, 2, 3, 4, 5, 6 ORDER BY 8 DESC, 1, 2, 3, 4`, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := []Failure{}
	truncated := false
	for rows.Next() {
		var x Failure
		if err := rows.Scan(&x.Provider, &x.Model, &x.Outcome, &x.ErrorType, &x.HTTPStatus, &x.ProviderErrorCode, &x.ErrorMessage,
			&x.Count, &x.Requests, &x.Recovered, &x.LastAt); err != nil {
			return nil, false, err
		}
		if limit > 0 && len(out) >= limit {
			truncated = true
			continue
		}
		out = append(out, x)
	}
	return out, truncated, rows.Err()
}

// FinalError is what callers received for failed requests.
type FinalError struct {
	ErrorCode  string `json:"error_code"`
	HTTPStatus int    `json:"http_status,omitempty"`
	Count      int64  `json:"count"`
}

// FinalErrors groups failed requests by router0 error code and HTTP status.
func FinalErrors(ctx context.Context, db Querier, f Filter, limit int) ([]FinalError, bool, error) {
	w, args := f.where()
	rows, err := db.Query(ctx, `SELECT COALESCE(rm.error_code, '(none)'), COALESCE(rm.http_status, 0)::int, COUNT(*)`+from+w+
		` AND rm.status = 'error' GROUP BY 1, 2 ORDER BY 3 DESC, 1, 2`, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := []FinalError{}
	truncated := false
	for rows.Next() {
		var e FinalError
		if err := rows.Scan(&e.ErrorCode, &e.HTTPStatus, &e.Count); err != nil {
			return nil, false, err
		}
		if limit > 0 && len(out) >= limit {
			truncated = true
			continue
		}
		out = append(out, e)
	}
	return out, truncated, rows.Err()
}

// Month is month-to-date spend and a straight-line month-end projection.
type Month struct {
	Month            string  `json:"month"` // YYYY-MM (UTC)
	SpendUSD         float64 `json:"spend_usd"`
	ProjectedUSD     float64 `json:"projected_usd"`
	DaysElapsed      float64 `json:"days_elapsed"`
	DaysInMonth      int     `json:"days_in_month"`
	UnpricedRequests int64   `json:"unpriced_requests"`
	Method           string  `json:"method"`
}

// MonthToDate ignores f.From/f.To: it reads the current UTC month up to now.
// The projection is spend / days elapsed × days in the month (at least one day
// elapsed, so the first hours of a month do not explode the estimate).
func MonthToDate(ctx context.Context, db Querier, f Filter, now time.Time) (Month, error) {
	now = now.UTC()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	f.From, f.To = start, now
	s, err := Totals(ctx, db, f)
	if err != nil {
		return Month{}, err
	}
	days := int(end.Sub(start).Hours() / 24)
	elapsed := now.Sub(start).Hours() / 24
	basis := elapsed
	if basis < 1 {
		basis = 1
	}
	proj := s.EstimatedCostUSD / basis * float64(days)
	return Month{Month: start.Format("2006-01"), SpendUSD: s.EstimatedCostUSD, ProjectedUSD: proj,
		DaysElapsed: float64(int64(elapsed*100+0.5)) / 100, DaysInMonth: days, UnpricedRequests: s.UnpricedRequests,
		Method: "estimate: month-to-date spend / days elapsed (min 1) x days in month; assumes the same daily rate"}, nil
}

// Options lists the filter values that occur in the org's request log in [from, to).
type Options struct {
	Tokens    []TokenOption `json:"tokens"`
	Models    []string      `json:"models"`
	Providers []string      `json:"providers"`
	Aliases   []string      `json:"aliases"`
}

// TokenOption is a service token that made requests.
type TokenOption struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Revoked bool   `json:"revoked"`
}

// FilterOptions returns the distinct tokens, models, providers and aliases seen in [from, to).
func FilterOptions(ctx context.Context, db Querier, orgID string, fromT, to time.Time) (Options, error) {
	o := Options{Tokens: []TokenOption{}, Models: []string{}, Providers: []string{}, Aliases: []string{}}
	rows, err := db.Query(ctx, `
SELECT DISTINCT rm.service_token_id::text, t.name, t.revoked_at IS NOT NULL
  FROM request_metadata rm JOIN service_tokens t ON t.id = rm.service_token_id AND t.org_id = rm.org_id
 WHERE rm.org_id = $1::uuid AND rm.created_at >= $2 AND rm.created_at < $3 ORDER BY 2`, orgID, fromT, to)
	if err != nil {
		return o, err
	}
	for rows.Next() {
		var t TokenOption
		if err := rows.Scan(&t.ID, &t.Name, &t.Revoked); err != nil {
			rows.Close()
			return o, err
		}
		o.Tokens = append(o.Tokens, t)
	}
	rows.Close()
	for _, q := range []struct {
		sql string
		dst *[]string
	}{
		{`SELECT DISTINCT COALESCE(canonical_model, model) FROM request_metadata WHERE org_id = $1::uuid AND created_at >= $2 AND created_at < $3 ORDER BY 1`, &o.Models},
		{`SELECT DISTINCT provider FROM request_metadata WHERE org_id = $1::uuid AND created_at >= $2 AND created_at < $3 AND provider <> 'none' ORDER BY 1`, &o.Providers},
		{`SELECT DISTINCT alias FROM request_metadata WHERE org_id = $1::uuid AND created_at >= $2 AND created_at < $3 AND alias IS NOT NULL ORDER BY 1`, &o.Aliases},
	} {
		rows, err := db.Query(ctx, q.sql, orgID, fromT, to)
		if err != nil {
			return o, err
		}
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				rows.Close()
				return o, err
			}
			*q.dst = append(*q.dst, v)
		}
		rows.Close()
	}
	return o, nil
}

// MatchedTokens lists the token names a TokenName filter matches in the org.
func MatchedTokens(ctx context.Context, db Querier, orgID, name string) ([]string, error) {
	rows, err := db.Query(ctx, `SELECT name FROM service_tokens WHERE org_id = $1::uuid
		AND (name = $2 OR left(name, length($2) + 1) = $2 || '-') ORDER BY name`, orgID, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ErrorCause is one reason requests failed: the router0 error code and status
// callers received, the requested model, the agent (service token) that sent them, and the provider error behind it (the
// last failed attempt's code and message). Requests refused before routing
// (budget, allowlist, ...) have no provider error.
type ErrorCause struct {
	Key               string  `json:"key"` // stable id within one response ("other" = the rest)
	ErrorCode         string  `json:"error_code"`
	HTTPStatus        int     `json:"http_status,omitempty"`
	Model             string  `json:"model"`
	Agent             string  `json:"agent"`    // service token name ("(no token)" when none; "(several)" for "other")
	Provider          *string `json:"provider"` // provider of the last failed attempt
	ProviderErrorCode *string `json:"provider_error_code"`
	// ErrorMessage is the provider's message on the cause's most recent request
	// (sanitised, <= 500 bytes); null = none stored.
	ErrorMessage *string   `json:"error_message"`
	Count        int64     `json:"count"`
	Share        float64   `json:"share"`             // of failed requests
	Contribution float64   `json:"rate_contribution"` // of all requests: the error-rate points this cause adds
	LastAt       time.Time `json:"last_at"`
}

// ErrorCausePoint counts one cause's failed requests in one bucket.
type ErrorCausePoint struct {
	Start  time.Time `json:"start"`
	Key    string    `json:"key"`
	Errors int64     `json:"errors"`
}

// causeNorm masks every whitespace-separated word containing a digit (ids,
// counts, versions), so per-request details do not split one cause.
const causeNorm = `regexp_replace(COALESCE(la.error_message, ''), '\S*[0-9]\S*', '#', 'g')`

// ErrorCauses ranks why the filter's requests failed, most frequent first, and
// buckets them by UTC "hour" or "day". The top `limit` causes are returned;
// the rest are merged into one "other" cause. totalRequests (all requests in
// the filter) is the denominator of each cause's rate contribution.
func ErrorCauses(ctx context.Context, db Querier, f Filter, bucket string, limit int, totalRequests int64) ([]ErrorCause, []ErrorCausePoint, error) {
	if bucket != "hour" && bucket != "day" {
		return nil, nil, errors.New("analytics: bucket must be hour or day")
	}
	w, args := f.where()
	rows, err := db.Query(ctx, `
SELECT date_trunc('`+bucket+`', rm.created_at AT TIME ZONE 'UTC') AS b,
       COALESCE(rm.error_code, '(none)'), COALESCE(rm.http_status, 0)::int, COALESCE(rm.canonical_model, rm.model, '(unknown)'),
       COALESCE(t.name, '(no token)'), la.provider, la.provider_error_code, `+causeNorm+`,
       (ARRAY_AGG(la.error_message ORDER BY rm.created_at DESC) FILTER (WHERE la.error_message IS NOT NULL))[1],
       COUNT(*), MAX(rm.created_at)`+from+`
  LEFT JOIN LATERAL (
    SELECT ra.provider, ra.provider_error_code, ra.error_message FROM request_attempts ra
     WHERE ra.zer0_request_id = rm.zer0_request_id AND ra.org_id = rm.org_id AND ra.outcome = 'error'
     ORDER BY ra.attempt_order DESC LIMIT 1) la ON true`+w+` AND rm.status = 'error'
 GROUP BY 1, 2, 3, 4, 5, 6, 7, 8 ORDER BY 1`, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	type group struct {
		c    ErrorCause
		pts  map[time.Time]int64
		msgT time.Time
	}
	groups := map[string]*group{}
	var order []string
	var totalErrors int64
	for rows.Next() {
		var (
			b              time.Time
			c              ErrorCause
			norm           string
			n              int64
			last           time.Time
			provider, perr *string
			msg            *string
		)
		if err := rows.Scan(&b, &c.ErrorCode, &c.HTTPStatus, &c.Model, &c.Agent, &provider, &perr, &norm, &msg, &n, &last); err != nil {
			return nil, nil, err
		}
		b = time.Date(b.Year(), b.Month(), b.Day(), b.Hour(), 0, 0, 0, time.UTC)
		id := strings.Join([]string{c.ErrorCode, strconv.Itoa(c.HTTPStatus), c.Model, c.Agent, deref(provider), deref(perr), norm}, "\x00")
		g, ok := groups[id]
		if !ok {
			c.Provider, c.ProviderErrorCode = provider, perr
			g = &group{c: c, pts: map[time.Time]int64{}}
			groups[id] = g
			order = append(order, id)
		}
		g.c.Count += n
		g.pts[b] += n
		if last.After(g.c.LastAt) {
			g.c.LastAt = last
		}
		if msg != nil && last.After(g.msgT) {
			g.c.ErrorMessage, g.msgT = msg, last
		}
		totalErrors += n
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := groups[order[i]].c, groups[order[j]].c
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		return a.LastAt.After(b.LastAt)
	})
	causes := []ErrorCause{}
	other := ErrorCause{Key: "other", ErrorCode: "(other)", Model: "(several)", Agent: "(several)"}
	byBucket := map[time.Time]map[string]int64{}
	add := func(key string, pts map[time.Time]int64) {
		for t, n := range pts {
			if byBucket[t] == nil {
				byBucket[t] = map[string]int64{}
			}
			byBucket[t][key] += n
		}
	}
	for i, id := range order {
		g := groups[id]
		if limit > 0 && i >= limit {
			other.Count += g.c.Count
			if g.c.LastAt.After(other.LastAt) {
				other.LastAt = g.c.LastAt
			}
			add("other", g.pts)
			continue
		}
		g.c.Key = "c" + strconv.Itoa(i+1)
		causes = append(causes, g.c)
		add(g.c.Key, g.pts)
	}
	if other.Count > 0 {
		causes = append(causes, other)
	}
	for i := range causes {
		causes[i].Share = ratio(causes[i].Count, totalErrors)
		causes[i].Contribution = ratio(causes[i].Count, totalRequests)
	}
	series := []ErrorCausePoint{}
	for t, m := range byBucket {
		for k, n := range m {
			series = append(series, ErrorCausePoint{Start: t, Key: k, Errors: n})
		}
	}
	sort.Slice(series, func(i, j int) bool {
		if !series[i].Start.Equal(series[j].Start) {
			return series[i].Start.Before(series[j].Start)
		}
		return series[i].Key < series[j].Key
	})
	return causes, series, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ratio is n/d rounded to 4 decimals (0 when d is 0).
func ratio(n, d int64) float64 {
	if d == 0 {
		return 0
	}
	return float64(int64(float64(n)/float64(d)*10000+0.5)) / 10000
}
