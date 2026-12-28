package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zer0-router/zer0/internal/analytics"
	"github.com/zer0-router/zer0/internal/zer0"
)

type fakeStore struct {
	gotOrg     string
	err        error
	gotFrom    time.Time
	gotTo      time.Time
	gotFilter  UsageFilter
	gotBucket  string
	series     []UsageBucket
	burn       map[string]KeyBurn
	storeCalls int
}

func (f *fakeStore) TokenIDs(_ context.Context, org string) (map[string]string, error) {
	return map[string]string{"m": "22222222-2222-2222-2222-222222222222", "gemini-4-argon @ meshapi": "33333333-3333-3333-3333-333333333333"}, f.err
}

func (f *fakeStore) Models(_ context.Context, org, q string) ([]ModelInfo, error) {
	f.gotOrg = org
	if f.err != nil {
		return nil, f.err
	}
	return []ModelInfo{{ID: "b-model", Providers: []string{"groq"}}, {ID: "a-model", Providers: []string{"openrouter"}}}, nil
}

func (f *fakeStore) Keys(_ context.Context, org string) ([]KeyInfo, error) {
	f.gotOrg = org
	rem := 4.5
	return []KeyInfo{
		{ID: "k-main", Provider: "openrouter", Label: "main", Status: "active", MonthSpendUSD: 1.5, BalanceStatus: "ok", RemainingUSD: &rem,
			BalancePolledAt: "2026-03-15T10:00:00Z"},
		{ID: "k-bad", Provider: "openrouter", Label: "bad", Status: "error", MonthSpendUSD: 0.5},
		{ID: "k-g", Provider: "groq", Label: "g", Status: "active"},
	}, nil
}

func (f *fakeStore) UsageSeries(_ context.Context, org string, from, to time.Time, bucket string, flt UsageFilter) ([]UsageBucket, error) {
	f.gotOrg, f.gotFrom, f.gotTo, f.gotBucket, f.gotFilter = org, from, to, bucket, flt
	f.storeCalls++
	return f.series, f.err
}

func (f *fakeStore) Reliability(_ context.Context, org string, from, to time.Time, flt UsageFilter, limit int) (ReliabilityResult, error) {
	f.gotOrg, f.gotFrom, f.gotTo, f.gotFilter = org, from, to, flt
	f.storeCalls++
	if f.err != nil {
		return ReliabilityResult{}, f.err
	}
	return ReliabilityResult{
		Summary:     ReliabilitySummary{Requests: 10, Errors: 2, FailoverRequests: 3, RecoveredByFailover: 2, FailedAfterFailover: 1, SuccessLatencyMs: &Latency{P50: 100, P90: 200, P95: 300, P99: 400}},
		FinalErrors: []FinalError{{ErrorCode: "rate_limit_exceeded", HTTPStatus: 429, Count: 2}},
		Providers:   []ProviderReliability{{Provider: "groq", AttemptsOK: 8, AttemptsError: 3}},
		Failures:    []AttemptFailure{{Provider: "groq", Outcome: "error", ErrorType: "rate_limit", Count: 3}},
	}, nil
}

func (f *fakeStore) Latency(_ context.Context, org string, from, to time.Time, groupBy string, flt UsageFilter, limit int) ([]analytics.Stats, bool, error) {
	f.gotOrg, f.gotFrom, f.gotTo, f.gotFilter, f.gotBucket = org, from, to, flt, groupBy
	f.storeCalls++
	if f.err != nil {
		return nil, false, f.err
	}
	p := func(v int64) *int64 { return &v }
	return []analytics.Stats{
		{Key: "gemini-4-argon @ meshapi", Requests: 4, LatencyMs: analytics.Percentiles{P50: p(800), P95: p(2100)}, TTFTMs: analytics.Percentiles{P50: p(400), P95: p(900)}, StreamedRequests: 2},
		{Key: "claude-haiku-5-5 @ anthropic", Requests: 9, LatencyMs: analytics.Percentiles{P50: p(500), P95: p(3000)}},
	}, false, nil
}

func (f *fakeStore) MatchedTokens(_ context.Context, org, name string) ([]string, error) {
	return []string{name + "-2026-12"}, nil
}

func (f *fakeStore) KeyBurn(_ context.Context, org string, from, to time.Time) (map[string]KeyBurn, error) {
	f.gotOrg, f.gotFrom, f.gotTo = org, from, to
	return f.burn, f.err
}

func (f *fakeStore) Usage(_ context.Context, org string, from, to time.Time, groupBy string, flt UsageFilter, limit int) (UsageResult, error) {
	f.gotOrg, f.gotFrom, f.gotTo, f.gotFilter = org, from, to, flt
	f.storeCalls++
	if f.err != nil {
		return UsageResult{}, f.err
	}
	return UsageResult{Rows: []UsageRow{{Key: "m", Requests: 2, EstimatedCostUSD: 1}}, Totals: UsageRow{Key: "total", Requests: 2, EstimatedCostUSD: 1}, Count: 1}, nil
}

const org = "11111111-1111-1111-1111-111111111111"

const dash = "https://dash.example.com"

// allowAll stands in for the Zer0 identity gate (tested in identity_test.go):
// every tool call carries a valid identity.
type allowAll struct{}

func (allowAll) Check(context.Context, string, string, string) zer0.Decision {
	return zer0.Decision{Allowed: true}
}

func newSrv(st *fakeStore) *Server {
	return New(Config{Tokens: []string{"tok-a", "tok-b"}, OrgID: org, PublicURL: dash + "/", Identity: allowAll{}}, st)
}

// fixedNow pins the tools' clock for a test.
func fixedNow(t *testing.T, at time.Time) {
	t.Helper()
	old := now
	now = func() time.Time { return at }
	t.Cleanup(func() { now = old })
}

func post(s *Server, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	return w
}

func decodeBody(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	return m
}

func TestAuth(t *testing.T) {
	s := newSrv(&fakeStore{})
	body := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	for name, tok := range map[string]string{"missing": "", "wrong": "nope", "prefix": "tok-"} {
		w := post(s, tok, body)
		if w.Code != 401 {
			t.Errorf("%s: code %d", name, w.Code)
		}
		if m := decodeBody(t, w); m["error"] == nil || m["jsonrpc"] != "2.0" {
			t.Errorf("%s: want JSON-RPC error body, got %v", name, m)
		}
	}
	for _, tok := range []string{"tok-a", "tok-b"} {
		if w := post(s, tok, body); w.Code != 200 {
			t.Errorf("%s: code %d", tok, w.Code)
		}
	}
	// service tokens are not accepted
	if w := post(s, "r0-sk-abc", body); w.Code != 401 {
		t.Errorf("service token: %d", w.Code)
	}
}

func TestDisabledWhenNoToken(t *testing.T) {
	for _, cfg := range []Config{{}, {OrgID: org}, {Tokens: []string{"x"}}} {
		s := New(cfg, &fakeStore{})
		if w := post(s, "x", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); w.Code != 401 {
			t.Errorf("cfg %+v: %d", cfg, w.Code)
		}
		if w := post(s, "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); w.Code != 401 {
			t.Errorf("cfg %+v empty bearer: %d", cfg, w.Code)
		}
	}
}

func TestConfigFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if c, err := ConfigFromEnv(env(nil)); err != nil || len(c.Tokens) != 0 {
		t.Fatalf("unset: %v %v", c, err)
	}
	if _, err := ConfigFromEnv(env(map[string]string{"ROUTER0_MCP_TOKEN": "a"})); err == nil {
		t.Fatal("token without org must error")
	}
	c, err := ConfigFromEnv(env(map[string]string{"ROUTER0_MCP_TOKEN": " a, b ,", "ROUTER0_MCP_ORG": org}))
	if err != nil || len(c.Tokens) != 2 || c.Tokens[1] != "b" || c.PublicURL != "" {
		t.Fatalf("%v %v", c, err)
	}
	c, _ = ConfigFromEnv(env(map[string]string{"ROUTER0_MCP_TOKEN": "a", "ROUTER0_MCP_ORG": org, "ROUTER0_PUBLIC_URL": " https://d.example.com/ "}))
	if c.PublicURL != "https://d.example.com" {
		t.Fatalf("public url: %q", c.PublicURL)
	}
	// The old name ROUTER0_DASHBOARD_URL is no longer read.
	c, _ = ConfigFromEnv(env(map[string]string{"ROUTER0_MCP_TOKEN": "a", "ROUTER0_MCP_ORG": org, "ROUTER0_DASHBOARD_URL": "https://old.example.com"}))
	if c.PublicURL != "" {
		t.Fatalf("old name must be ignored: %q", c.PublicURL)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	s := newSrv(&fakeStore{})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/mcp", nil))
	if w.Code != 405 {
		t.Fatalf("%d", w.Code)
	}
}

func TestInitialize(t *testing.T) {
	s := newSrv(&fakeStore{})
	for in, want := range map[string]string{"2025-03-26": "2025-03-26", "2025-06-18": "2025-06-18", "1999-01-01": "2025-06-18"} {
		w := post(s, "tok-a", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+in+`"}}`)
		res := decodeBody(t, w)["result"].(map[string]any)
		if res["protocolVersion"] != want {
			t.Errorf("%s -> %v", in, res["protocolVersion"])
		}
		if _, ok := res["capabilities"].(map[string]any)["tools"]; !ok {
			t.Error("no tools capability")
		}
		if res["serverInfo"].(map[string]any)["name"] != "router0" {
			t.Error("serverInfo")
		}
		if w.Header().Get("Mcp-Session-Id") != "" {
			t.Error("must be stateless")
		}
	}
	w := post(s, "tok-a", `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if w.Code != 202 || w.Body.Len() != 0 {
		t.Fatalf("notification: %d %q", w.Code, w.Body.String())
	}
}

func TestBatchAndBadJSON(t *testing.T) {
	s := newSrv(&fakeStore{})
	if w := post(s, "tok-a", `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`); w.Code != 400 {
		t.Errorf("batch: %d", w.Code)
	}
	if w := post(s, "tok-a", `{nope`); w.Code != 400 {
		t.Errorf("bad json: %d", w.Code)
	}
	w := post(s, "tok-a", `{"jsonrpc":"2.0","id":9,"method":"resources/list"}`)
	if e := decodeBody(t, w)["error"].(map[string]any); e["code"].(float64) != -32601 {
		t.Errorf("unknown method: %v", e)
	}
}

func TestToolsList(t *testing.T) {
	s := newSrv(&fakeStore{})
	res := decodeBody(t, post(s, "tok-a", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))["result"].(map[string]any)
	tools := res["tools"].([]any)
	names := map[string]bool{}
	for _, x := range tools {
		tl := x.(map[string]any)
		names[tl["name"].(string)] = true
		if tl["annotations"].(map[string]any)["readOnlyHint"] != true {
			t.Errorf("%v not readOnly", tl["name"])
		}
		sch := tl["inputSchema"].(map[string]any)
		if sch["type"] != "object" {
			t.Errorf("%v schema", tl["name"])
		}
		if tl["description"].(string) == "" {
			t.Errorf("%v no description", tl["name"])
		}
		props, _ := sch["properties"].(map[string]any)
		for _, injected := range []string{"audience", "conversation", "asker_slack_id", "org", "org_id"} {
			if _, bad := props[injected]; bad {
				t.Errorf("%v declares %s", tl["name"], injected)
			}
		}
	}
	for _, n := range []string{"list_models", "list_providers", "get_credits", "get_usage", "get_usage_timeseries", "get_reliability", "get_latency"} {
		if !names[n] {
			t.Errorf("missing %s", n)
		}
	}
	if len(tools) != 7 {
		t.Errorf("want 7 tools, got %d", len(tools))
	}
	for _, x := range tools {
		if d := x.(map[string]any)["description"].(string); !strings.Contains(d, "dashboard") || !strings.Contains(d, "Use for") {
			t.Errorf("%v: description must say when to use it and mention dashboard links", x.(map[string]any)["name"])
		}
	}
}

func call(t *testing.T, s *Server, name, args string) map[string]any {
	t.Helper()
	w := post(s, "tok-a", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	m := decodeBody(t, w)
	if m["error"] != nil {
		return map[string]any{"rpcError": m["error"]}
	}
	return m["result"].(map[string]any)
}

func TestToolCallsHappy(t *testing.T) {
	st := &fakeStore{}
	s := newSrv(st)

	r := call(t, s, "list_models", `{}`)
	if r["isError"] == true {
		t.Fatal(r)
	}
	models := r["structuredContent"].(map[string]any)["models"].([]any)
	if models[0].(map[string]any)["id"] != "a-model" {
		t.Errorf("not sorted: %v", models)
	}
	if st.gotOrg != org {
		t.Errorf("org %q", st.gotOrg)
	}
	// text content equals structured JSON
	var fromText map[string]any
	_ = json.Unmarshal([]byte(r["content"].([]any)[0].(map[string]any)["text"].(string)), &fromText)
	if len(fromText["models"].([]any)) != 2 {
		t.Errorf("text: %v", fromText)
	}
	if got := call(t, s, "list_models", `{"limit":1}`)["structuredContent"].(map[string]any); got["truncated"] != true || got["total"].(float64) != 2 {
		t.Errorf("limit: %v", got)
	}

	p := call(t, s, "list_providers", `{}`)["structuredContent"].(map[string]any)["providers"].([]any)
	if len(p) != 2 || p[1].(map[string]any)["provider"] != "openrouter" || p[1].(map[string]any)["active_keys"].(float64) != 1 || p[1].(map[string]any)["month_spend_usd"].(float64) != 2 {
		t.Errorf("providers: %v", p)
	}
	if k := call(t, s, "get_credits", `{}`)["structuredContent"].(map[string]any)["keys"].([]any); len(k) != 3 {
		t.Errorf("credits: %v", k)
	}
	u := call(t, s, "get_usage", `{"period":"last_month","group_by":"token","limit":5}`)["structuredContent"].(map[string]any)
	if u["group_by"] != "token" || u["totals"].(map[string]any)["requests"].(float64) != 2 || u["total"].(float64) != 1 || u["truncated"] != false {
		t.Errorf("usage: %v", u)
	}
	// Each service-token group links to that token's analytics page.
	if g := u["groups"].([]any)[0].(map[string]any); g["url"] != dash+"/dashboard/analytics/agents/22222222-2222-2222-2222-222222222222" {
		t.Errorf("token group url: %v", g)
	}
	if g := sc(t, s, "get_usage", `{}`)["groups"].([]any)[0].(map[string]any); g["url"] != nil {
		t.Errorf("model groups have no page: %v", g)
	}
	// no arguments at all is fine
	if r := call(t, s, "get_usage", `null`); r["isError"] == true {
		t.Errorf("defaults: %v", r)
	}
}

func TestToolCallErrors(t *testing.T) {
	st := &fakeStore{}
	s := newSrv(st)
	for name, c := range map[string][2]string{
		"bad period":    {"get_usage", `{"period":"forever"}`},
		"bad group":     {"get_usage", `{"group_by":"org"}`},
		"big limit":     {"get_usage", `{"limit":51}`},
		"providers big": {"list_providers", `{"limit":51}`},
		"credits big":   {"get_credits", `{"limit":51}`},
		"latency big":   {"get_latency", `{"limit":51}`},
		"bad type":      {"list_models", `{"limit":"x"}`},
		"models big":    {"list_models", `{"limit":201}`},
		"unknown arg":   {"list_models", `{"limit":3,"org_id":"x"}`},
	} {
		r := call(t, s, c[0], c[1])
		if name == "unknown arg" {
			// extra fields are ignored; org can never be chosen by the caller
			if r["isError"] == true || st.gotOrg != org {
				t.Errorf("%s: %v org=%s", name, r, st.gotOrg)
			}
			continue
		}
		if r["isError"] != true {
			t.Errorf("%s: want isError, got %v", name, r)
		}
	}
	if r := call(t, s, "nope", `{}`); r["rpcError"] == nil {
		t.Errorf("unknown tool: %v", r)
	}
	// store failure: isError, no internal detail leaked
	s = newSrv(&fakeStore{err: errors.New("pq: secret-host down")})
	r := call(t, s, "list_models", `{}`)
	if r["isError"] != true || strings.Contains(r["content"].([]any)[0].(map[string]any)["text"].(string), "secret-host") {
		t.Errorf("store error: %v", r)
	}
}

func TestPeriod(t *testing.T) {
	now := time.Date(2026, 3, 15, 10, 0, 0, 0, time.UTC)
	f, to, _ := period("last_month", now)
	if f.Month() != 2 || to.Month() != 3 || to.Day() != 1 {
		t.Errorf("%v %v", f, to)
	}
	f, _, _ = period("today", now)
	if f.Hour() != 0 || f.Day() != 15 {
		t.Errorf("%v", f)
	}
}

func sc(t *testing.T, s *Server, name, args string) map[string]any {
	t.Helper()
	r := call(t, s, name, args)
	if r["isError"] == true || r["rpcError"] != nil {
		t.Fatalf("%s %s: %v", name, args, r)
	}
	return r["structuredContent"].(map[string]any)
}

func errText(t *testing.T, s *Server, name, args string) string {
	t.Helper()
	r := call(t, s, name, args)
	if r["isError"] != true {
		t.Fatalf("%s %s: want isError, got %v", name, args, r)
	}
	return r["content"].([]any)[0].(map[string]any)["text"].(string)
}

func TestDashboardLinks(t *testing.T) {
	want := map[string]string{
		"list_models": "/dashboard/catalog", "list_providers": "/dashboard/keys", "get_credits": "/dashboard/keys",
		"get_usage": "/dashboard/analytics", "get_usage_timeseries": "/dashboard/analytics", "get_reliability": "/dashboard/analytics",
		"get_latency": "/dashboard/analytics",
	}
	s := newSrv(&fakeStore{})
	for name, page := range want {
		if got := sc(t, s, name, `{}`)["url"]; got != dash+page {
			t.Errorf("%s url = %v", name, got)
		}
	}
	if got := sc(t, s, "get_usage", `{"group_by":"token"}`); got["tokens_url"] != dash+"/dashboard/tokens" || got["url"] != dash+"/dashboard/analytics" {
		t.Errorf("token urls: %v %v", got["url"], got["tokens_url"])
	}
	if got := sc(t, s, "get_usage", `{}`); got["tokens_url"] != nil {
		t.Errorf("tokens_url only for token views: %v", got["tokens_url"])
	}
	// unset or unusable dashboard URL: no url field at all
	for _, bad := range []string{"", "dash.example.com", "javascript:alert(1)", "ftp://x", "https://x/?a=b"} {
		s := New(Config{Tokens: []string{"tok-a"}, OrgID: org, PublicURL: bad, Identity: allowAll{}}, &fakeStore{})
		for name := range want {
			got := sc(t, s, name, `{"group_by":"token"}`)
			if _, ok := got["url"]; ok {
				t.Errorf("%q %s: url must be omitted, got %v", bad, name, got["url"])
			}
			if _, ok := got["tokens_url"]; ok {
				t.Errorf("%q %s: tokens_url must be omitted", bad, name)
			}
		}
	}
}

func TestCustomRange(t *testing.T) {
	at := time.Date(2026, 3, 15, 10, 30, 0, 0, time.UTC)
	fixedNow(t, at)
	st := &fakeStore{}
	s := newSrv(st)

	u := sc(t, s, "get_usage", `{"from":"2026-03-01","to":"2026-03-07","token":" billing-app ","model":"m1","provider":"groq"}`)
	if u["period"] != "custom" || u["from"] != "2026-03-01T00:00:00Z" || u["to"] != "2026-03-08T00:00:00Z" {
		t.Errorf("date range (to date is inclusive): %v %v %v", u["period"], u["from"], u["to"])
	}
	if st.gotFilter != (UsageFilter{Token: "billing-app", Model: "m1", Provider: "groq"}) || st.gotOrg != org {
		t.Errorf("filter %+v org %s", st.gotFilter, st.gotOrg)
	}
	if f := u["filters"].(map[string]any); f["token"] != "billing-app" || len(f) != 3 {
		t.Errorf("filters echoed: %v", f)
	}
	// RFC 3339 with offset, open end and future end are both clamped to now
	u = sc(t, s, "get_usage", `{"from":"2026-03-14T12:00:00+02:00"}`)
	if u["from"] != "2026-03-14T10:00:00Z" || u["to"] != "2026-03-15T10:30:00Z" {
		t.Errorf("open range: %v %v", u["from"], u["to"])
	}
	if u = sc(t, s, "get_usage", `{"from":"2026-03-14","to":"2026-12-31"}`); u["to"] != "2026-03-15T10:30:00Z" {
		t.Errorf("future to not clamped: %v", u["to"])
	}
	// exactly the cap is fine
	sc(t, s, "get_usage", `{"from":"2025-12-13T10:30:00Z"}`)

	calls := st.storeCalls
	for name, c := range map[string][2]string{
		"both":         {`{"period":"7d","from":"2026-03-01"}`, "either period or from/to"},
		"to only":      {`{"to":"2026-03-01"}`, "to needs from"},
		"garbage":      {`{"from":"yesterday"}`, "from must be a date"},
		"garbage to":   {`{"from":"2026-03-01","to":"03/05/2026"}`, "to must be a date"},
		"reversed":     {`{"from":"2026-03-10","to":"2026-03-01"}`, "from must be before to"},
		"future":       {`{"from":"2026-04-01"}`, "from must be in the past"},
		"too long":     {`{"from":"2025-01-01","to":"2026-03-01"}`, "at most 92 days"},
		"just over":    {`{"from":"2025-12-13T10:29:59Z"}`, "at most 92 days"},
		"long filter":  {`{"token":"` + strings.Repeat("x", 201) + `"}`, "at most 200 characters"},
		"number range": {`{"from":20260301}`, "invalid arguments"},
	} {
		for _, tool := range []string{"get_usage", "get_usage_timeseries", "get_reliability"} {
			if tool == "get_reliability" && name == "long filter" {
				continue
			}
			if got := errText(t, s, tool, c[0]); !strings.Contains(got, c[1]) {
				t.Errorf("%s/%s: %q", tool, name, got)
			}
		}
	}
	if st.storeCalls != calls {
		t.Errorf("invalid ranges must not reach the store (%d calls)", st.storeCalls-calls)
	}
}

func TestUsageTimeseries(t *testing.T) {
	at := time.Date(2026, 3, 15, 10, 30, 0, 0, time.UTC)
	fixedNow(t, at)
	st := &fakeStore{series: []UsageBucket{
		{Start: time.Date(2026, 3, 14, 0, 0, 0, 0, time.UTC), UsageRow: UsageRow{Requests: 3, Errors: 1, InputTokens: 30, OutputTokens: 15, EstimatedCostUSD: 1.5}},
		{Start: time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC), UsageRow: UsageRow{Requests: 1, EstimatedCostUSD: 0.5}},
	}}
	s := newSrv(st)

	r := sc(t, s, "get_usage_timeseries", `{"period":"7d","token":"billing-app"}`)
	b := r["buckets"].([]any)
	if r["bucket"] != "day" || st.gotBucket != "day" || len(b) != 8 {
		t.Fatalf("7d: bucket %v, %d rows", r["bucket"], len(b))
	}
	first, last := b[0].(map[string]any), b[7].(map[string]any)
	if first["start"] != "2026-03-08T00:00:00Z" || first["requests"].(float64) != 0 || last["start"] != "2026-03-15T00:00:00Z" || last["requests"].(float64) != 1 {
		t.Errorf("zero fill / order: %v ... %v", first, last)
	}
	if _, hasKey := first["key"]; hasKey {
		t.Errorf("bucket rows have no key: %v", first)
	}
	if d := b[6].(map[string]any); d["errors"].(float64) != 1 || d["estimated_cost_usd"].(float64) != 1.5 {
		t.Errorf("bucket: %v", d)
	}
	if tot := r["totals"].(map[string]any); tot["requests"].(float64) != 4 || tot["estimated_cost_usd"].(float64) != 2 {
		t.Errorf("totals: %v", tot)
	}
	if r["total"].(float64) != 8 || r["truncated"] != false {
		t.Errorf("total/truncated: %v %v", r["total"], r["truncated"])
	}
	if st.gotFilter.Token != "billing-app" || st.gotOrg != org {
		t.Errorf("filter %+v org %s", st.gotFilter, st.gotOrg)
	}

	// auto: hourly for short ranges
	st.series = []UsageBucket{{Start: time.Date(2026, 3, 15, 9, 0, 0, 0, time.UTC), UsageRow: UsageRow{Requests: 2}}}
	r = sc(t, s, "get_usage_timeseries", `{"period":"today"}`)
	b = r["buckets"].([]any)
	if r["bucket"] != "hour" || len(b) != 11 || b[9].(map[string]any)["requests"].(float64) != 2 || b[10].(map[string]any)["start"] != "2026-03-15T10:00:00Z" {
		t.Errorf("today hourly: %v %d", r["bucket"], len(b))
	}
	if r = sc(t, s, "get_usage_timeseries", `{"from":"2026-03-13T10:30:00Z"}`); r["bucket"] != "hour" {
		t.Errorf("48h auto: %v", r["bucket"])
	}
	if r = sc(t, s, "get_usage_timeseries", `{"from":"2026-03-13T10:29:00Z"}`); r["bucket"] != "day" {
		t.Errorf(">48h auto: %v", r["bucket"])
	}
	// bucket caps: hourly up to 7 days (169 rows), daily up to 92 days (93 rows)
	if r = sc(t, s, "get_usage_timeseries", `{"period":"7d","bucket":"hour"}`); len(r["buckets"].([]any)) != 169 {
		t.Errorf("7d hourly rows: %d", len(r["buckets"].([]any)))
	}
	if r = sc(t, s, "get_usage_timeseries", `{"from":"2025-12-13T10:30:00Z","bucket":"day"}`); len(r["buckets"].([]any)) != 93 {
		t.Errorf("92d daily rows: %d", len(r["buckets"].([]any)))
	}
	calls := st.storeCalls
	if got := errText(t, s, "get_usage_timeseries", `{"period":"30d","bucket":"hour"}`); !strings.Contains(got, "at most 7 days") {
		t.Errorf("hourly cap: %q", got)
	}
	if got := errText(t, s, "get_usage_timeseries", `{"bucket":"minute"}`); !strings.Contains(got, "bucket must be one of") {
		t.Errorf("bad bucket: %q", got)
	}
	if st.storeCalls != calls {
		t.Error("rejected bucket reached the store")
	}
	st.err = errors.New("pq: secret-host down")
	if got := errText(t, s, "get_usage_timeseries", `{}`); strings.Contains(got, "secret-host") {
		t.Errorf("leak: %q", got)
	}
}

func TestReliability(t *testing.T) {
	at := time.Date(2026, 3, 15, 10, 30, 0, 0, time.UTC)
	fixedNow(t, at)
	st := &fakeStore{}
	s := newSrv(st)
	r := sc(t, s, "get_reliability", `{}`)
	if r["period"] != "7d" || !st.gotFrom.Equal(at.AddDate(0, 0, -7)) || st.gotOrg != org {
		t.Errorf("default window: %v from %v org %s", r["period"], st.gotFrom, st.gotOrg)
	}
	sum := r["summary"].(map[string]any)
	if sum["error_rate"].(float64) != 0.2 || sum["failover_requests"].(float64) != 3 || sum["recovered_by_failover"].(float64) != 2 ||
		sum["success_latency_ms"].(map[string]any)["p95"].(float64) != 300 {
		t.Errorf("summary: %v", sum)
	}
	if f := r["attempt_failures"].([]any)[0].(map[string]any); f["provider"] != "groq" || f["error_type"] != "rate_limit" || f["count"].(float64) != 3 {
		t.Errorf("failures: %v", f)
	}
	if e := r["final_errors"].([]any)[0].(map[string]any); e["error_code"] != "rate_limit_exceeded" || e["http_status"].(float64) != 429 {
		t.Errorf("final errors: %v", e)
	}
	if p := r["providers"].([]any)[0].(map[string]any); p["attempts_error"].(float64) != 3 || p["success_latency_ms"] != nil {
		t.Errorf("providers: %v", p)
	}
	if r = sc(t, s, "get_reliability", `{"from":"2026-03-10","to":"2026-03-11"}`); r["period"] != "custom" || r["to"] != "2026-03-12T00:00:00Z" {
		t.Errorf("custom: %v", r)
	}
	if tot, ok := r["total"].(map[string]any); !ok || r["truncated"] != false {
		t.Errorf("total/truncated: %v %v", r["total"], r["truncated"])
	} else if _, ok := tot["final_errors"]; !ok && len(tot) != 0 {
		t.Errorf("total: %v", tot)
	}
	if got := errText(t, s, "get_reliability", `{"limit":51}`); !strings.Contains(got, "between 1 and 50") {
		t.Errorf("limit: %q", got)
	}
	st.err = errors.New("pq: secret-host down")
	if got := errText(t, s, "get_reliability", `{}`); strings.Contains(got, "secret-host") {
		t.Errorf("leak: %q", got)
	}
}

func TestCreditsRunout(t *testing.T) {
	at := time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC) // balance polled 2h earlier
	fixedNow(t, at)
	st := &fakeStore{burn: map[string]KeyBurn{
		"k-main": {CostUSD: 3.5, First: at.AddDate(0, 0, -30)}, // 0.5/day over the full 7 days
		"k-bad":  {CostUSD: 9, First: at.AddDate(0, 0, -30)},   // no balance -> no estimate
	}}
	s := newSrv(st)
	r := sc(t, s, "get_credits", `{}`)
	if !st.gotFrom.Equal(at.AddDate(0, 0, -7)) || !st.gotTo.Equal(at) || st.gotOrg != org {
		t.Errorf("burn window %v..%v org %s", st.gotFrom, st.gotTo, st.gotOrg)
	}
	if m, _ := r["runout_method"].(string); !strings.Contains(m, "ESTIMATE") {
		t.Errorf("method must be labelled an estimate: %q", m)
	}
	keys := r["keys"].([]any)
	main := keys[0].(map[string]any)
	ro := main["runout_estimate"].(map[string]any)
	// 4.5 remaining / 0.5 per day = 9 days from the poll at 10:00 -> 2026-03-24, 8.9 days from now
	if ro["estimate"] != true || ro["burn_usd_per_day"].(float64) != 0.5 || ro["basis_days"].(float64) != 7 ||
		ro["days_left"].(float64) != 8.9 || ro["runout_date"] != "2026-03-24" {
		t.Errorf("runout: %v", ro)
	}
	for _, i := range []int{1, 2} {
		k := keys[i].(map[string]any)
		if v, ok := k["runout_estimate"]; !ok || v != nil {
			t.Errorf("%v: runout_estimate must be null, got %v", k["label"], v)
		}
	}
	// internal key ids never leave the server
	if body := post(s, "tok-a", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_credits","arguments":{}}}`).Body.String(); strings.Contains(body, "k-main") {
		t.Errorf("key id leaked: %s", body)
	}

	// a key first used 2 days ago is averaged over 2 days, not 7
	st.burn = map[string]KeyBurn{"k-main": {CostUSD: 3, First: at.AddDate(0, 0, -2)}}
	ro = sc(t, s, "get_credits", `{}`)["keys"].([]any)[0].(map[string]any)["runout_estimate"].(map[string]any)
	if ro["burn_usd_per_day"].(float64) != 1.5 || ro["basis_days"].(float64) != 2 {
		t.Errorf("short history: %v", ro)
	}
	// no recent spend: no estimate
	st.burn = nil
	if v := sc(t, s, "get_credits", `{}`)["keys"].([]any)[0].(map[string]any)["runout_estimate"]; v != nil {
		t.Errorf("no burn: %v", v)
	}
	st.err = errors.New("pq: secret-host down")
	if got := errText(t, s, "get_credits", `{}`); strings.Contains(got, "secret-host") {
		t.Errorf("leak: %q", got)
	}
}

func TestEstimateRunoutEdges(t *testing.T) {
	at := time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)
	f := func(v float64) *float64 { return &v }
	burn := KeyBurn{CostUSD: 7, First: at.AddDate(0, 0, -10)}
	if r := estimateRunout(KeyInfo{RemainingUSD: f(0), BalanceStatus: "exhausted"}, burn, at); r == nil || r.DaysLeft != 0 || r.RunoutDate != "2026-03-15" {
		t.Errorf("exhausted: %+v", r)
	}
	if r := estimateRunout(KeyInfo{RemainingUSD: f(5), BalanceStatus: "error"}, burn, at); r != nil {
		t.Errorf("stale balance after a failed poll must give no estimate: %+v", r)
	}
	if r := estimateRunout(KeyInfo{RemainingUSD: f(1e12), BalanceStatus: "ok"}, KeyBurn{CostUSD: 1e-9}, at); r == nil || r.DaysLeft != 3650 {
		t.Errorf("huge: %+v", r)
	}
	// stale poll already past the projected run-out: 0 days left, never negative
	if r := estimateRunout(KeyInfo{RemainingUSD: f(1), BalanceStatus: "ok", BalancePolledAt: "2026-03-01T00:00:00Z"}, burn, at); r == nil || r.DaysLeft != 0 {
		t.Errorf("stale: %+v", r)
	}
}

// The three questions Zer0 is asked (SMA-159) map onto tool arguments.
func TestAnalyticsQuestions(t *testing.T) {
	at := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	fixedNow(t, at)
	st := &fakeStore{}
	s := newSrv(st)

	// "What did sales0 spend this week?"
	got := sc(t, s, "get_usage", `{"token":"sales0","period":"7d"}`)
	if st.gotFilter.Token != "sales0" || !st.gotFrom.Equal(at.AddDate(0, 0, -7)) || got["matched_tokens"].([]any)[0] != "sales0-2026-12" {
		t.Fatalf("sales0 week: %+v %v", st.gotFilter, got["matched_tokens"])
	}

	// "Which model failed most yesterday?"
	got = sc(t, s, "get_reliability", `{"period":"yesterday"}`)
	day := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	if !st.gotFrom.Equal(day) || !st.gotTo.Equal(day.AddDate(0, 0, 1)) || got["period"] != "yesterday" {
		t.Fatalf("yesterday window: %v %v", st.gotFrom, st.gotTo)
	}
	if _, ok := got["models"]; !ok {
		t.Fatal("reliability must list models")
	}

	// "How slow is gemini-4-argon on Mesh?" ("Mesh" normalises to meshapi)
	got = sc(t, s, "get_latency", `{"model":"gemini-4-argon","provider":"Mesh"}`)
	if st.gotFilter.Model != "gemini-4-argon" || st.gotFilter.Provider != "meshapi" || st.gotBucket != "model_provider" || !st.gotFrom.Equal(at.AddDate(0, 0, -7)) {
		t.Fatalf("latency args: %+v %s %v", st.gotFilter, st.gotBucket, st.gotFrom)
	}
	rows := got["rows"].([]any)
	first := rows[0].(map[string]any)
	if len(rows) != 2 || first["key"] != "claude-haiku-5-5 @ anthropic" { // slowest p95 first
		t.Fatalf("latency rows: %v", rows)
	}
	if errText(t, s, "get_latency", `{"group_by":"nope"}`) == "" {
		t.Fatal("bad group_by")
	}
}

// The usage tools filter by request kind, web search included. list_models
// takes model kinds only: search is not a model.
func TestKindArguments(t *testing.T) {
	st := &fakeStore{}
	s := newSrv(st)
	usage := []string{"get_usage", "get_usage_timeseries", "get_reliability", "get_latency"}
	for _, name := range usage {
		st.gotFilter = UsageFilter{}
		got := sc(t, s, name, `{"kind":"search"}`)
		if st.gotFilter.Kind != "search" || got["filters"].(map[string]any)["kind"] != "search" {
			t.Errorf("%s: filter %+v, echoed %v", name, st.gotFilter, got["filters"])
		}
		if msg := errText(t, s, name, `{"kind":"image"}`); !strings.Contains(msg, "kind must be chat, embedding or search") {
			t.Errorf("%s bad kind: %q", name, msg)
		}
	}
	if msg := errText(t, s, "list_models", `{"kind":"search"}`); !strings.Contains(msg, "kind must be chat or embedding") {
		t.Errorf("list_models kind=search: %q", msg)
	}

	var out struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				InputSchema struct {
					Properties map[string]struct {
						Enum []string `json:"enum"`
					} `json:"properties"`
				} `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	w := post(s, "tok-a", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	enums := map[string]string{}
	for _, tl := range out.Result.Tools {
		enums[tl.Name] = strings.Join(tl.InputSchema.Properties["kind"].Enum, ",")
	}
	for _, name := range usage {
		if enums[name] != "chat,embedding,search" {
			t.Errorf("%s kind enum %q", name, enums[name])
		}
	}
	if enums["list_models"] != "chat,embedding" {
		t.Errorf("list_models kind enum %q", enums["list_models"])
	}
}

// TestListConventions: the agent standard's list rules. Every read tool carries
// readOnlyHint; every list result has `total` and `truncated`; `limit` defaults to
// 20 and is at most 50, except the model list (at most 200).
func TestListConventions(t *testing.T) {
	s := newSrv(&fakeStore{})
	for _, name := range []string{"list_models", "list_providers", "get_credits", "get_usage", "get_usage_timeseries", "get_reliability", "get_latency"} {
		got := sc(t, s, name, `{}`)
		if _, ok := got["total"]; !ok {
			t.Errorf("%s: no total", name)
		}
		if _, ok := got["truncated"].(bool); !ok {
			t.Errorf("%s: no truncated", name)
		}
	}
	p := sc(t, s, "list_providers", `{"limit":1}`)
	if p["total"].(float64) != 2 || p["truncated"] != true || len(p["providers"].([]any)) != 1 {
		t.Errorf("providers limit: %v", p)
	}
	c := sc(t, s, "get_credits", `{"limit":2}`)
	if c["total"].(float64) != 3 || c["truncated"] != true || len(c["keys"].([]any)) != 2 {
		t.Errorf("credits limit: %v", c)
	}
	l := sc(t, s, "get_latency", `{"limit":1}`)
	if l["total"].(float64) != 2 || l["truncated"] != true || len(l["rows"].([]any)) != 1 {
		t.Errorf("latency limit: %v", l)
	}
	rows := sc(t, s, "get_latency", `{"group_by":"token"}`)["rows"].([]any)
	if r := rows[1].(map[string]any); r["url"] != dash+"/dashboard/analytics/agents/33333333-3333-3333-3333-333333333333" {
		t.Errorf("latency token url: %v", r)
	}
	if r := rows[0].(map[string]any); r["url"] != nil {
		t.Errorf("unknown token: no url: %v", r)
	}
	sc(t, s, "list_models", `{"limit":200}`)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer tok-a")
	s.ServeHTTP(w, req)
	var out struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				Annotations map[string]any `json:"annotations"`
				InputSchema map[string]any `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out.Result.Tools) == 0 {
		t.Fatalf("tools/list: %v %s", err, w.Body.String())
	}
	for _, tl := range out.Result.Tools {
		if tl.Annotations["readOnlyHint"] != true {
			t.Errorf("%s: read tool without readOnlyHint", tl.Name)
		}
		lim, ok := tl.InputSchema["properties"].(map[string]any)["limit"].(map[string]any)
		if !ok {
			continue
		}
		want := float64(maxLimit)
		if tl.Name == "list_models" {
			want = maxModels
		}
		if lim["maximum"] != want {
			t.Errorf("%s: limit maximum %v, want %v", tl.Name, lim["maximum"], want)
		}
	}
}
