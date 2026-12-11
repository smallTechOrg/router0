package analytics

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zer0-router/zer0/internal/testutil/testdb"
)

type fixture struct {
	pool          *pgxpool.Pool
	org, otherOrg string
	sales, sales2 string // tokens sales0-2026-12, sales0-staging
	other         string // token other-app
}

func setup(t *testing.T) fixture {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	testdb.Migrate(t, dsn)
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	f := fixture{pool: pool, org: uuid.NewString(), otherOrg: uuid.NewString()}
	ctx := context.Background()
	for _, o := range []string{f.org, f.otherOrg} {
		mustExec(t, pool, `INSERT INTO orgs (id, name) VALUES ($1, $2)`, o, "an-"+o)
		o := o
		t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM orgs WHERE id = $1`, o) })
	}
	tok := func(org, name string) string {
		id := uuid.NewString()
		mustExec(t, pool, `INSERT INTO service_tokens (id, org_id, name, token_prefix, token_hash) VALUES ($1,$2,$3,'p',$4)`, id, org, name, "h-"+id)
		return id
	}
	f.sales, f.sales2, f.other = tok(f.org, "sales0-2026-12"), tok(f.org, "sales0-staging"), tok(f.org, "other-app")
	tok(f.org, "sales0x") // must not match "sales0"
	return f
}

func mustExec(t *testing.T, p *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := p.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

type row struct {
	org, tok, provider, model, canonical, status, src, code, alias string
	in, out, latency, attempts                                     int
	ttft                                                           *int
	cost                                                           float64
	at                                                             time.Time
}

func (f fixture) insert(t *testing.T, r row) string {
	t.Helper()
	rid := "r0-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	var src, code, alias, tok any
	if r.src != "" {
		src = r.src
	}
	if r.code != "" {
		code = r.code
	}
	if r.alias != "" {
		alias = r.alias
	}
	if r.tok != "" {
		tok = r.tok
	}
	mustExec(t, f.pool, `INSERT INTO request_metadata (org_id, service_token_id, zer0_request_id, provider, model, canonical_model, status,
		input_tokens, output_tokens, latency_ms, attempt_count, ttft_ms, estimated_cost_usd, cost_source, error_code, alias, stream, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12::int,$13,$14,$15,$16,$12::int IS NOT NULL,$17)`,
		r.org, tok, rid, r.provider, r.model, r.canonical, r.status, r.in, r.out, r.latency, r.attempts, r.ttft, r.cost, src, code, alias, r.at)
	return rid
}

func (f fixture) attempt(t *testing.T, rid, org, provider, model, outcome, class string, http int, at time.Time) {
	t.Helper()
	var c, h, msg any
	if class != "" {
		c, msg = class, provider+" says "+class
	}
	if http != 0 {
		h = http
	}
	mustExec(t, f.pool, `INSERT INTO request_attempts (zer0_request_id, org_id, provider, model, status, outcome, error_class, http_status, provider_error_code, error_message, created_at)
		VALUES ($1,$2,$3,$4,$5,$5,$6,$7,$8,$9,$10)`, rid, org, provider, model, outcome, c, h, c, msg, at)
}

func ip(v int) *int { return &v }

func TestAnalyticsQueries(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Hour)
	h0 := now.Add(-3 * time.Hour)
	// sales0: two Mesh gemini-4-argon (one streamed), one failover that recovered.
	r1 := f.insert(t, row{org: f.org, tok: f.sales, provider: "meshapi", model: "google/gemini-4-argon", canonical: "gemini-4-argon", status: "success",
		in: 100, out: 50, latency: 1000, attempts: 1, ttft: ip(300), cost: 0.0014, src: "catalog", at: h0.Add(time.Minute)})
	r2 := f.insert(t, row{org: f.org, tok: f.sales2, provider: "meshapi", model: "google/gemini-4-argon", canonical: "gemini-4-argon", status: "success",
		in: 100, out: 50, latency: 3000, attempts: 2, cost: 0.0014, src: "catalog", alias: "smart", at: h0.Add(2 * time.Minute)})
	f.attempt(t, r1, f.org, "meshapi", "google/gemini-4-argon", "success", "", 0, h0)
	f.attempt(t, r2, f.org, "anthropic", "claude-haiku-5-5", "error", "rate_limit", 429, h0)
	f.attempt(t, r2, f.org, "meshapi", "google/gemini-4-argon", "success", "", 0, h0)
	// other-app: an unpriced success and a failure.
	f.insert(t, row{org: f.org, tok: f.other, provider: "meshapi", model: "acme/x", canonical: "x", status: "success", in: 10, out: 10, latency: 200, attempts: 1, src: "unknown", at: h0.Add(time.Hour)})
	r4 := f.insert(t, row{org: f.org, tok: f.other, provider: "none", model: "x", canonical: "x", status: "error", code: "rate_limited", latency: 50, attempts: 1, at: h0.Add(time.Hour)})
	f.attempt(t, r4, f.org, "meshapi", "acme/x", "error", "rate_limit", 429, h0.Add(time.Hour))
	// another org: never visible.
	f.insert(t, row{org: f.otherOrg, provider: "meshapi", model: "google/gemini-4-argon", canonical: "gemini-4-argon", status: "success", in: 1e6, out: 1e6, latency: 99999, attempts: 9, cost: 99, src: "catalog", at: h0})

	base := Filter{OrgID: f.org, From: now.Add(-24 * time.Hour), To: now.Add(time.Hour)}
	tot, err := Totals(ctx, f.pool, base)
	if err != nil {
		t.Fatal(err)
	}
	if tot.Requests != 4 || tot.Errors != 1 || tot.UnpricedRequests != 1 || tot.FailoverRequests != 1 || tot.Recovered != 1 ||
		tot.EstimatedCostUSD != 0.0028 || tot.StreamedRequests != 1 || *tot.TTFTMs.P50 != 300 || tot.ErrorRate != 0.25 {
		t.Fatalf("totals: %+v", tot)
	}

	// Token name "sales0" matches sales0-2026-12 and sales0-staging, not sales0x or other orgs.
	sales := base
	sales.TokenName = "sales0"
	st, err := Totals(ctx, f.pool, sales)
	if err != nil || st.Requests != 2 || st.EstimatedCostUSD != 0.0028 {
		t.Fatalf("token prefix: %+v %v", st, err)
	}
	if names, err := MatchedTokens(ctx, f.pool, f.org, "sales0"); err != nil || strings.Join(names, ",") != "sales0-2026-12,sales0-staging" {
		t.Fatalf("matched: %v %v", names, err)
	}

	lat, _, err := Breakdown(ctx, f.pool, Filter{OrgID: f.org, From: base.From, To: base.To, Model: "gemini-4-argon", Provider: "meshapi"}, "model_provider", 10)
	if err != nil || len(lat) != 1 || lat[0].Key != "gemini-4-argon @ meshapi" || *lat[0].LatencyMs.P50 != 2000 || *lat[0].TTFTMs.P95 != 300 {
		t.Fatalf("latency: %+v %v", lat, err)
	}
	byAlias, _, err := Breakdown(ctx, f.pool, base, "alias", 10)
	if err != nil || len(byAlias) != 2 {
		t.Fatalf("alias: %+v %v", byAlias, err)
	}
	if _, _, err := Breakdown(ctx, f.pool, base, "x; DROP TABLE orgs", 10); err != ErrBadGroup {
		t.Fatalf("bad group: %v", err)
	}

	fails, _, err := Failures(ctx, f.pool, base, 10)
	if err != nil || len(fails) != 2 {
		t.Fatalf("failures: %+v %v", fails, err)
	}
	for _, x := range fails {
		if x.Provider == "anthropic" && (x.Model != "claude-haiku-5-5" || x.Recovered != 1 || *x.HTTPStatus != 429 ||
			x.ErrorMessage == nil || !strings.HasPrefix(*x.ErrorMessage, "anthropic says ")) {
			t.Errorf("anthropic failure: %+v", x)
		}
		if x.Provider == "meshapi" && x.Recovered != 0 {
			t.Errorf("mesh failure: %+v", x)
		}
	}
	anth := base
	anth.Provider = "anthropic"
	if fa, _, err := Failures(ctx, f.pool, anth, 10); err != nil || len(fa) != 1 {
		t.Fatalf("attempt provider filter: %+v %v", fa, err)
	}

	pts, err := Series(ctx, f.pool, base, "hour", "token")
	if err != nil || len(pts) != 3 {
		t.Fatalf("series: %+v %v", pts, err)
	}
	filled := Fill(nil, now.Add(-3*time.Hour), now, "hour")
	if len(filled) != 3 || !filled[0].Start.Equal(now.Add(-3*time.Hour)) {
		t.Fatalf("fill: %+v", filled)
	}
	m, err := MonthToDate(ctx, f.pool, base, now.Add(time.Hour))
	if err != nil || m.SpendUSD < 0.0028 || m.ProjectedUSD < m.SpendUSD || m.DaysInMonth < 28 {
		t.Fatalf("month: %+v %v", m, err)
	}
	o, err := FilterOptions(ctx, f.pool, f.org, base.From, base.To)
	if err != nil || len(o.Tokens) != 3 || len(o.Aliases) != 1 || strings.Join(o.Providers, ",") != "meshapi" {
		t.Fatalf("options: %+v %v", o, err)
	}
}

func TestErrorCauses(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Hour)
	h0 := now.Add(-3 * time.Hour)
	fail := func(model, code string, at time.Time, attempts ...[2]string) {
		rid := f.insert(t, row{org: f.org, tok: f.sales, provider: "meshapi", model: model, canonical: model, status: "error", code: code, attempts: len(attempts), at: at})
		for i, a := range attempts {
			mustExec(t, f.pool, `INSERT INTO request_attempts (zer0_request_id, org_id, provider, model, status, outcome, error_class, http_status,
				provider_error_code, error_message, attempt_order, created_at) VALUES ($1,$2,$3,$4,'error','error','bad_request',400,'invalid_request',$5,$6,$7)`,
				rid, f.org, a[0], model, a[1], i, at)
		}
	}
	tc := `tool_choice: type "tool" and "any" are not supported for this model.`
	// Three tool_choice failures (the last attempt's message wins; the request id inside it does not split the cause).
	for i := 0; i < 3; i++ {
		fail("claude-sonnet-5-5", "upstream_rejected_request", h0.Add(time.Duration(i)*time.Minute),
			[2]string{"anthropic", "first attempt"}, [2]string{"meshapi", tc + " (request req_" + strconv.Itoa(1000+i) + ")"})
	}
	fail("claude-sonnet-5-5", "upstream_rejected_request", h0.Add(time.Hour), [2]string{"meshapi", "max_tokens: field required"})
	fail("gpt-5", "token_budget_exceeded", h0.Add(time.Hour)) // refused before routing
	for i := 0; i < 5; i++ {
		f.insert(t, row{org: f.org, tok: f.sales, provider: "meshapi", model: "gpt-5", canonical: "gpt-5", status: "success", attempts: 1, at: h0})
	}
	flt := Filter{OrgID: f.org, From: h0.Add(-time.Hour), To: now.Add(time.Hour)}
	causes, series, err := ErrorCauses(ctx, f.pool, flt, "hour", 2, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(causes) != 3 {
		t.Fatalf("causes %+v", causes)
	}
	top := causes[0]
	if top.Key != "c1" || top.Count != 3 || top.Model != "claude-sonnet-5-5" || top.Agent != "sales0-2026-12" || deref(top.Provider) != "meshapi" ||
		!strings.HasPrefix(deref(top.ErrorMessage), tc) || top.Share != 0.6 || top.Contribution != 0.3 {
		t.Fatalf("top cause %+v msg %q", top, deref(top.ErrorMessage))
	}
	if causes[2].Key != "other" || causes[2].Count != 1 || causes[2].Agent != "(several)" {
		t.Fatalf("other %+v", causes[2])
	}
	var sum int64
	for _, p := range series {
		sum += p.Errors
	}
	if sum != 5 {
		t.Fatalf("series %+v", series)
	}
	// The same error from another agent is a separate cause.
	rid := f.insert(t, row{org: f.org, tok: f.other, provider: "meshapi", model: "claude-sonnet-5-5", canonical: "claude-sonnet-5-5", status: "error",
		code: "upstream_rejected_request", attempts: 1, at: h0.Add(5 * time.Minute)})
	mustExec(t, f.pool, `INSERT INTO request_attempts (zer0_request_id, org_id, provider, model, status, outcome, error_class, http_status,
		provider_error_code, error_message, attempt_order, created_at) VALUES ($1,$2,'meshapi','claude-sonnet-5-5','error','error','bad_request',400,'invalid_request',$3,0,$4)`,
		rid, f.org, tc, h0.Add(5*time.Minute))
	causes, _, err = ErrorCauses(ctx, f.pool, flt, "hour", 0, 11)
	if err != nil {
		t.Fatal(err)
	}
	agents := map[string]int64{}
	for _, c := range causes {
		if c.ErrorMessage != nil && strings.HasPrefix(*c.ErrorMessage, tc) {
			agents[c.Agent] += c.Count
		}
	}
	if agents["sales0-2026-12"] != 3 || agents["other-app"] != 1 || len(agents) != 2 {
		t.Fatalf("tool_choice causes by agent: %v", agents)
	}

	// Other orgs and filters apply.
	none, _, err := ErrorCauses(ctx, f.pool, Filter{OrgID: f.otherOrg, From: flt.From, To: flt.To}, "hour", 8, 0)
	if err != nil || len(none) != 0 {
		t.Fatalf("other org %v %v", none, err)
	}
}
