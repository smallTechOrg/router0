package mcp

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zer0-router/zer0/internal/catalog"
	"github.com/zer0-router/zer0/internal/keys"
	"github.com/zer0-router/zer0/internal/testutil/testdb"
)

func TestPGStoreUsageScopedToOrg(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	testdb.Migrate(t, dsn)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	mk := func() (orgID, tokID string) {
		orgID, tokID = uuid.NewString(), uuid.NewString()
		must(t, pool, `INSERT INTO orgs (id, name) VALUES ($1,$2)`, orgID, "mcp-"+orgID)
		must(t, pool, `INSERT INTO service_tokens (id, org_id, name, token_prefix, token_hash) VALUES ($1,$2,'billing-app','p',$3)`, tokID, orgID, "h-"+tokID)
		t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM orgs WHERE id=$1`, orgID) })
		return
	}
	a, atok := mk()
	b, btok := mk()
	ins := func(org, tok, model, status string, cost float64) {
		must(t, pool, `INSERT INTO request_metadata (zer0_request_id, org_id, service_token_id, provider, model, canonical_model,
			status, input_tokens, output_tokens, estimated_cost_usd) VALUES ($1,$2,$3,'groq',$4,$4,$5,10,5,$6)`,
			uuid.NewString(), org, tok, model, status, cost)
	}
	ins(a, atok, "m1", "success", 1.5)
	ins(a, atok, "m1", "error", 0.5)
	ins(a, atok, "m2", "success", 0.25)
	ins(b, btok, "other", "success", 99)

	st := NewPGStore(pool, catalog.NewRepository(pool), keys.NewRepository(pool))
	now := time.Now().UTC()
	res, err := st.Usage(ctx, a, now.Add(-time.Hour), now.Add(time.Hour), "model", UsageFilter{}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || res.Rows[0].Key != "m1" || res.Rows[0].Requests != 2 || res.Rows[0].Errors != 1 || !res.Truncated || res.Count < 2 {
		t.Fatalf("rows: %+v", res)
	}
	// Cost counts successful requests only (as budgets do): the error row's 0.5 is not spend.
	if res.Totals.Requests != 3 || res.Totals.EstimatedCostUSD != 1.75 {
		t.Fatalf("total: %+v", res.Totals)
	}
	res, err = st.Usage(ctx, a, now.Add(-time.Hour), now.Add(time.Hour), "token", UsageFilter{}, 10)
	if err != nil || len(res.Rows) != 1 || res.Rows[0].Key != "billing-app" {
		t.Fatalf("token group: %+v %v", res, err)
	}
	if _, err := st.Keys(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Models(ctx, a, "x"); err != nil {
		t.Fatal(err)
	}
}

// seedOrg creates an org with a user, one provider key and two service tokens
// ("billing-app", "other-app"); both test orgs use the same names on purpose.
type seededOrg struct{ org, key, billing, other string }

func seedOrg(t *testing.T, pool *pgxpool.Pool, provider string) seededOrg {
	t.Helper()
	ctx := context.Background()
	o := seededOrg{org: uuid.NewString(), key: uuid.NewString(), billing: uuid.NewString(), other: uuid.NewString()}
	user := uuid.NewString()
	must(t, pool, `INSERT INTO orgs (id, name) VALUES ($1,$2)`, o.org, "mcp-"+o.org)
	must(t, pool, `INSERT INTO users (id, email, password_hash) VALUES ($1,$2,'x')`, user, "mcp-"+user+"@test.local")
	must(t, pool, `INSERT INTO provider_keys (id, user_id, org_id, provider, label, ciphertext, nonce, status) VALUES ($1,$2,$3,$4,'main','\x00','\x00','active')`,
		o.key, user, o.org, provider)
	must(t, pool, `INSERT INTO service_tokens (id, org_id, name, token_prefix, token_hash) VALUES ($1,$2,'billing-app','p',$3)`, o.billing, o.org, "h-"+o.billing)
	must(t, pool, `INSERT INTO service_tokens (id, org_id, name, token_prefix, token_hash) VALUES ($1,$2,'other-app','p',$3)`, o.other, o.org, "h-"+o.other)
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM orgs WHERE id=$1`, o.org)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id=$1`, user)
	})
	return o
}

type seedReq struct {
	tok, provider, model, status, code string
	key                                string
	cost                               float64
	latency, attempts, http            int
	at                                 time.Time
}

func (o seededOrg) request(t *testing.T, pool *pgxpool.Pool, r seedReq) string {
	t.Helper()
	id := "r0-" + uuid.NewString()
	must(t, pool, `INSERT INTO request_metadata (zer0_request_id, org_id, service_token_id, provider, model, canonical_model, provider_key_id,
		status, input_tokens, output_tokens, estimated_cost_usd, latency_ms, attempt_count, http_status, error_code, created_at)
		VALUES ($1,$2,$3,$4,$5,$5,NULLIF($6,'')::uuid,$7,10,5,$8,$9,$10,NULLIF($11,0),NULLIF($12,''),$13)`,
		id, o.org, r.tok, r.provider, r.model, r.key, r.status, r.cost, r.latency, r.attempts, r.http, r.code, r.at)
	return id
}

func (o seededOrg) attempt(t *testing.T, pool *pgxpool.Pool, reqID, provider, outcome, class, skip string, latency int, at time.Time) {
	t.Helper()
	must(t, pool, `INSERT INTO request_attempts (zer0_request_id, org_id, provider, model, status, outcome, error_class, skip_reason, latency_ms, created_at)
		VALUES ($1,$2,$3,'m',$4,$4,NULLIF($5,''),NULLIF($6,''),$7,$8)`, reqID, o.org, provider, outcome, class, skip, latency, at)
}

// Every richer-read query must only ever see the org it is asked about, even when
// another org has tokens, providers and models with the same names.
func TestPGStoreRicherReadsScopedToOrg(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	testdb.Migrate(t, dsn)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	h0 := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	h1 := h0.Add(time.Hour)
	from, to := h0.Add(-time.Hour), h0.Add(2*time.Hour)

	a := seedOrg(t, pool, "openrouter")
	b := seedOrg(t, pool, "openrouter")

	r1 := a.request(t, pool, seedReq{tok: a.billing, provider: "groq", model: "m1", status: "success", key: a.key, cost: 1.5, latency: 100, attempts: 1, at: h0.Add(10 * time.Minute)})
	r2 := a.request(t, pool, seedReq{tok: a.billing, provider: "none", model: "m1", status: "error", code: "rate_limit_exceeded", http: 429, latency: 50, attempts: 2, at: h0.Add(20 * time.Minute)})
	r3 := a.request(t, pool, seedReq{tok: a.other, provider: "openrouter", model: "m2", status: "success", key: a.key, cost: 0.25, latency: 300, attempts: 2, at: h1.Add(5 * time.Minute)})
	a.attempt(t, pool, r1, "groq", "success", "", "", 90, h0)
	a.attempt(t, pool, r2, "groq", "error", "rate_limit", "", 40, h0)
	a.attempt(t, pool, r2, "openrouter", "skipped", "", "credits_exhausted", 0, h0)
	a.attempt(t, pool, r3, "groq", "error", "transient", "", 30, h1)
	a.attempt(t, pool, r3, "openrouter", "success", "", "", 250, h1)

	// org B: same token name, provider and model, loud numbers that must never show up for A
	rb := b.request(t, pool, seedReq{tok: b.billing, provider: "groq", model: "m1", status: "success", key: b.key, cost: 99, latency: 99999, attempts: 5, at: h0.Add(10 * time.Minute)})
	rb2 := b.request(t, pool, seedReq{tok: b.billing, provider: "bprov", model: "m1", status: "error", code: "b_only", http: 500, attempts: 3, at: h1})
	b.attempt(t, pool, rb, "bprov", "success", "", "", 99999, h0)
	b.attempt(t, pool, rb2, "groq", "error", "auth", "", 1, h1)
	b.attempt(t, pool, rb2, "bprov", "skipped", "", "budget_exhausted", 0, h1)

	st := NewPGStore(pool, catalog.NewRepository(pool), keys.NewRepository(pool))

	// usage filtered by token NAME: B's token of the same name is not counted
	res, err := st.Usage(ctx, a.org, from, to, "model", UsageFilter{Token: "billing-app"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Totals.Requests != 2 || res.Totals.Errors != 1 || res.Totals.EstimatedCostUSD != 1.5 || len(res.Rows) != 1 || res.Rows[0].Key != "m1" {
		t.Fatalf("token filter: %+v", res)
	}
	res, err = st.Usage(ctx, a.org, from, to, "token", UsageFilter{}, 10)
	if err != nil || len(res.Rows) != 2 || res.Rows[0].Key != "billing-app" || res.Rows[0].EstimatedCostUSD != 1.5 || res.Rows[1].Key != "other-app" {
		t.Fatalf("by token name: %+v %v", res, err)
	}
	res, err = st.Usage(ctx, a.org, from, to, "token", UsageFilter{Model: "m2", Provider: "openrouter"}, 10)
	if err != nil || len(res.Rows) != 1 || res.Rows[0].Key != "other-app" || res.Totals.Requests != 1 {
		t.Fatalf("model+provider filter: %+v %v", res, err)
	}
	if res, err = st.Usage(ctx, a.org, from, to, "provider", UsageFilter{Provider: "bprov"}, 10); err != nil || len(res.Rows) != 0 || res.Totals.Requests != 0 {
		t.Fatalf("B-only provider visible from A: %+v %v", res, err)
	}
	// outside the window: nothing
	if res, err = st.Usage(ctx, a.org, from.Add(-48*time.Hour), from, "model", UsageFilter{}, 10); err != nil || res.Totals.Requests != 0 {
		t.Fatalf("window: %+v %v", res, err)
	}

	// time series
	hourly, err := st.UsageSeries(ctx, a.org, from, to, "hour", UsageFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(hourly) != 2 || !hourly[0].Start.Equal(h0) || hourly[0].Requests != 2 || hourly[0].Errors != 1 || hourly[0].EstimatedCostUSD != 1.5 ||
		!hourly[1].Start.Equal(h1) || hourly[1].Requests != 1 || hourly[1].EstimatedCostUSD != 0.25 || hourly[1].InputTokens != 10 {
		t.Fatalf("hourly: %+v", hourly)
	}
	daily, err := st.UsageSeries(ctx, a.org, from, to, "day", UsageFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var dreq int64
	var dcost float64
	for _, d := range daily {
		if d.Start.Hour() != 0 || d.Start.Location() != time.UTC {
			t.Errorf("day bucket not UTC midnight: %v", d.Start)
		}
		dreq += d.Requests
		dcost += d.EstimatedCostUSD
	}
	if dreq != 3 || dcost != 1.75 {
		t.Fatalf("daily: %+v", daily)
	}
	if got, err := st.UsageSeries(ctx, a.org, from, to, "hour", UsageFilter{Token: "other-app"}); err != nil || len(got) != 1 || !got[0].Start.Equal(h1) {
		t.Fatalf("series token filter: %+v %v", got, err)
	}
	if _, err := st.UsageSeries(ctx, a.org, from, to, "minute'; DROP TABLE orgs; --", UsageFilter{}); err == nil {
		t.Fatal("bad bucket must be rejected")
	}

	// burn per key: only A's key, successful requests only
	burn, err := st.KeyBurn(ctx, a.org, from, to)
	if err != nil {
		t.Fatal(err)
	}
	if len(burn) != 1 || burn[a.key].CostUSD != 1.75 || !burn[a.key].First.Equal(h0.Add(10*time.Minute)) {
		t.Fatalf("burn: %+v", burn)
	}
	if _, leaked := burn[b.key]; leaked {
		t.Fatal("B's key in A's burn")
	}
	ks, err := st.Keys(ctx, a.org)
	if err != nil || len(ks) != 1 || ks[0].ID != a.key || ks[0].Label != "main" {
		t.Fatalf("keys: %+v %v", ks, err)
	}

	// reliability
	rel, err := st.Reliability(ctx, a.org, from, to, UsageFilter{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	sum := rel.Summary
	if sum.Requests != 3 || sum.Errors != 1 || sum.FailoverRequests != 2 || sum.RecoveredByFailover != 1 || sum.FailedAfterFailover != 1 {
		t.Fatalf("summary: %+v", sum)
	}
	if l := sum.SuccessLatencyMs; l == nil || l.P50 != 200 || l.P99 != 298 { // successes: 100 ms and 300 ms
		t.Fatalf("latency: %+v", l)
	}
	if len(rel.FinalErrors) != 1 || rel.FinalErrors[0] != (FinalError{ErrorCode: "rate_limit_exceeded", HTTPStatus: 429, Count: 1}) {
		t.Fatalf("final errors: %+v", rel.FinalErrors)
	}
	if len(rel.Providers) != 2 || rel.Providers[0].Provider != "groq" || rel.Providers[0].AttemptsOK != 1 || rel.Providers[0].AttemptsError != 2 ||
		rel.Providers[0].SuccessLatencyMs.P50 != 90 || rel.Providers[1].Provider != "openrouter" || rel.Providers[1].AttemptsSkipped != 1 ||
		rel.Providers[1].SuccessLatencyMs.P50 != 250 {
		t.Fatalf("providers: %+v", rel.Providers)
	}
	want := map[AttemptFailure]bool{
		{Provider: "groq", Outcome: "error", ErrorType: "rate_limit", Count: 1}:                true,
		{Provider: "groq", Outcome: "error", ErrorType: "transient", Count: 1}:                 true,
		{Provider: "openrouter", Outcome: "skipped", ErrorType: "credits_exhausted", Count: 1}: true,
	}
	if len(rel.Failures) != 3 || rel.Truncated {
		t.Fatalf("failures: %+v", rel.Failures)
	}
	for _, f := range rel.Failures {
		if !want[f] {
			t.Errorf("unexpected failure row (other org?): %+v", f)
		}
	}
	if rel, err = st.Reliability(ctx, a.org, from, to, UsageFilter{}, 1); err != nil || !rel.Truncated || len(rel.Failures) != 1 || len(rel.Providers) != 1 {
		t.Fatalf("limit: %+v %v", rel, err)
	}
	// empty window: zero counts, no latency, no error
	rel, err = st.Reliability(ctx, a.org, from.Add(-48*time.Hour), from, UsageFilter{}, 10)
	if err != nil || rel.Summary.Requests != 0 || rel.Summary.SuccessLatencyMs != nil || len(rel.Providers) != 0 {
		t.Fatalf("empty: %+v %v", rel, err)
	}
	// an org id that is not a uuid is an error, not someone else's data
	if _, err := st.Reliability(ctx, "not-a-uuid", from, to, UsageFilter{}, 10); err == nil {
		t.Fatal("bad org id must fail")
	}

	// and B sees only B
	relB, err := st.Reliability(ctx, b.org, from, to, UsageFilter{}, 10)
	if err != nil || relB.Summary.Requests != 2 || len(relB.FinalErrors) != 1 || relB.FinalErrors[0].ErrorCode != "b_only" {
		t.Fatalf("B: %+v %v", relB, err)
	}
	if burnB, err := st.KeyBurn(ctx, b.org, from, to); err != nil || len(burnB) != 1 || burnB[b.key].CostUSD != 99 {
		t.Fatalf("B burn: %+v %v", burnB, err)
	}
}

func must(t *testing.T, p *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := p.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func TestPGStoreModelsShowAliasSteps(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	testdb.Migrate(t, dsn)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	o := seedOrg(t, pool, "groq")
	must(t, pool, `INSERT INTO org_model_catalog (org_id, canonical_model, provider, provider_model_id) VALUES ($1,'llama-3.3-70b','groq','llama-3.3-70b-versatile')`, o.org)
	repo := catalog.NewRepository(pool)
	if _, err := repo.SaveAlias(ctx, o.org, catalog.AliasSpec{Alias: "chain", Strategy: "round_robin", Capabilities: []string{"chat"},
		Steps: []catalog.AliasStep{{Provider: "meshapi", Model: "claude-haiku-4-5", Weight: 1}, {Model: "llama-3.3-70b", Weight: 2}}}, "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SaveAlias(ctx, o.org, catalog.AliasSpec{Alias: "dead", Steps: []catalog.AliasStep{{Model: "nothing-serves-this", Weight: 1}}}, "", true); err != nil {
		t.Fatal(err)
	}
	ms, err := NewPGStore(pool, repo, keys.NewRepository(pool)).Models(ctx, o.org, "")
	if err != nil {
		t.Fatal(err)
	}
	var chain *ModelInfo
	for i := range ms {
		switch ms[i].ID {
		case "chain":
			chain = &ms[i]
		case "dead":
			t.Fatalf("alias without a servable step listed: %+v", ms[i])
		}
	}
	if chain == nil || chain.AliasOf != "llama-3.3-70b" || chain.Strategy != "round_robin" || len(chain.Steps) != 2 ||
		chain.Steps[0] != (AliasStepInfo{Provider: "meshapi", Model: "claude-haiku-4-5", Weight: 1}) ||
		chain.Steps[1] != (AliasStepInfo{Provider: "any", Model: "llama-3.3-70b", Weight: 2}) ||
		len(chain.Providers) != 1 || chain.Providers[0] != "groq" {
		t.Fatalf("chain: %+v", chain)
	}
}

func TestPGStoreModelsEmbeddings(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	testdb.Migrate(t, dsn)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	o := seedOrg(t, pool, "meshapi")
	for _, row := range [][3]string{
		{"mistral-7b", "mistral/mistral-7b-instruct-v0", "chat"},
		{"mistral-embed", "mistral/mistral-embed", "embedding"},
		{"dall-e-3", "openai/dall-e-3", "image"},
	} {
		must(t, pool, `INSERT INTO org_model_catalog (org_id, canonical_model, provider, provider_model_id, kind) VALUES ($1,$2,'meshapi',$3,$4)`,
			o.org, row[0], row[1], row[2])
	}
	repo := catalog.NewRepository(pool)
	if _, err := repo.SaveAlias(ctx, o.org, catalog.AliasSpec{Alias: "vecs", Strategy: "ordered", Capabilities: []string{"embedding"},
		Steps: []catalog.AliasStep{{Model: "mistral-embed", Weight: 1}}}, "", true); err != nil {
		t.Fatal(err)
	}
	ms, err := NewPGStore(pool, repo, keys.NewRepository(pool)).Models(ctx, o.org, "")
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for _, m := range ms {
		kinds[m.ID] = m.Kind
	}
	if len(kinds) != 3 || kinds["mistral-7b"] != "chat" || kinds["mistral-embed"] != "embedding" || kinds["vecs"] != "embedding" {
		t.Fatalf("models: %v", kinds)
	}
}
