//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zer0-router/zer0/internal/testutil/mockprovider"
)

// Phase 10 (SMA-284): POST /v1/search.

func (tn *tenant) search(token string, body any, hdr map[string]string) resp {
	tn.e.t.Helper()
	return tn.e.do("POST", "/v1/search", token, body, hdr)
}

// p10tenant is a new org with these Tavily keys (labels tav-a, tav-b, …) and a
// service token "svc".
func (e *env) p10tenant(tavilyKeys ...string) (*tenant, string) {
	e.t.Helper()
	tn := e.newTenant("p10")
	for i, k := range tavilyKeys {
		tn.addKey("tavily", k, "tav-"+string(rune('a'+i)))
	}
	tok, _ := tn.token("svc")
	return tn, tok
}

// searchOK searches, asserts 200 and waits for the log row, so that its cost
// has been counted.
func (tn *tenant) searchOK(token string) (resp, J) {
	tn.e.t.Helper()
	r := tn.search(token, J{"query": "city news"}, nil)
	assertStatus(tn.e.t, r, 200)
	return r, tn.waitLog(r.header.Get("X-Router0-Request-Id"), 1)
}

// waitTavilyCheck waits for the background key check that follows adding a key.
func (tn *tenant) waitTavilyCheck() {
	tn.e.t.Helper()
	waitFor(tn.e.t, 5*time.Second, "the key check after key add", func() bool {
		var n int
		err := tn.e.pool.QueryRow(context.Background(),
			`SELECT count(*) FROM org_catalog_refreshes WHERE org_id = $1 AND provider = 'tavily'`, tn.orgID).Scan(&n)
		return err == nil && n == 1
	})
}

// tavilyBody is the body of the last search Tavily received.
func (e *env) tavilyBody() J {
	e.t.Helper()
	var body J
	for _, c := range e.tav.Calls() {
		if c.Path == "/search" {
			body = nil
			if err := json.Unmarshal(c.Body, &body); err != nil {
				e.t.Fatal(err)
			}
		}
	}
	return body
}

// noModelMessage fails when a search error refers to a missing model.
func noModelMessage(t *testing.T, r resp) {
	t.Helper()
	b := strings.ToLower(string(r.body))
	if strings.Contains(b, "model not found") || strings.Contains(b, "model_not_found") || strings.Contains(b, "the model") {
		t.Fatalf("a search error mentions a missing model: %s", r)
	}
}

func TestPhase10_Search(t *testing.T) {
	e := newEnv(t)
	tn, tok := e.p10tenant("tvly-mock-ok-a")

	r := tn.search(tok, J{"query": "Bengaluru metro"}, nil)
	assertStatus(t, r, 200)
	for k, want := range map[string]string{"X-Router0-Provider": "tavily", "X-Router0-Canonical-Model": "web-search",
		"X-Router0-Model": "search-basic", "X-Router0-Key": "tav-a", "X-Router0-Attempts": "1"} {
		if got := r.header.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	results := list(r.json()["results"])
	if id := r.header.Get("X-Router0-Request-Id"); len(r.json()) != 3 || r.json()["object"] != "search" || id == "" || r.json()["id"] != id || len(results) != 3 {
		t.Fatalf("body: %s", r)
	}
	// Provider order; HTTP dates become days and the undated result has null. Four
	// fields: neither raw_content nor last_updated.
	for i, date := range []any{"2025-03-11", nil, "2025-03-10"} {
		m, _ := results[i].(J)
		n := string(rune('1' + i))
		got, present := m["date"]
		if len(m) != 4 || m["url"] != "https://example.com/news/"+n || m["title"] != "Title "+n+" "+mockprovider.TavilyResultText ||
			m["snippet"] != "Snippet "+n+" "+mockprovider.TavilyResultText || !present || got != date {
			t.Errorf("result %d: %v", i, m)
		}
	}
	row := tn.waitLog(r.header.Get("X-Router0-Request-Id"), 1)
	if row["kind"] != "search" || row["canonical_model"] != "web-search" || row["provider_model_id"] != "search-basic" ||
		row["provider"] != "tavily" || row["status"] != "success" || row["cost_source"] != "table" ||
		!near(num(row["estimated_cost_usd"]), 0.008) || num(row["input_tokens"]) != 0 || num(row["output_tokens"]) != 0 || row["stream"] != false {
		t.Fatalf("log row: %v", row)
	}

	want := J{"query": "Bengaluru metro", "max_results": 10.0, "search_depth": "basic",
		"include_published_date": true, "include_usage": true}
	if got := e.tavilyBody(); !sameJSON(got, want) { // so neither include_answer nor auto_parameters
		t.Fatalf("minimal upstream body: %v", got)
	}

	// Every option is sent under Tavily's name; raw_content is a string, or null for an unreadable page.
	r = tn.search(tok, J{"query": "metro", "max_results": 2, "country": "in", "search_domain_filter": []string{"a.com", "-b.com"},
		"search_after_date_filter": "12/01/2026", "search_before_date_filter": "12/28/2026", "include_raw_content": true}, nil)
	assertStatus(t, r, 200)
	results = list(r.json()["results"])
	if len(results) != 2 || str(dig(results[0], "raw_content")) != "# Page 1 "+mockprovider.TavilyResultText {
		t.Fatalf("raw_content: %s", r)
	}
	if c, present := results[1].(J)["raw_content"]; !present || c != nil {
		t.Fatalf("unavailable raw_content must be null: %s", r)
	}
	want = J{"query": "metro", "max_results": 2.0, "search_depth": "basic", "include_published_date": true, "include_usage": true,
		"include_raw_content": "markdown", "country": "india", "start_date": "2026-12-01", "end_date": "2026-12-28",
		"include_domains": []any{"a.com"}, "exclude_domains": []any{"b.com"}}
	if got := e.tavilyBody(); !sameJSON(got, want) {
		t.Fatalf("full upstream body: %v", got)
	}
	assertStatus(t, tn.search(tok, J{"query": "metro", "country": "IN", "search_recency_filter": "week"}, nil), 200)
	want = J{"query": "metro", "max_results": 10.0, "search_depth": "basic", "include_published_date": true, "include_usage": true,
		"country": "india", "time_range": "week"}
	if got := e.tavilyBody(); !sameJSON(got, want) {
		t.Fatalf("recency upstream body: %v", got)
	}

	// No results is a success with an empty array.
	tn, tok = e.p10tenant("tvly-mock-empty-a")
	r, row = tn.searchOK(tok)
	if res, isList := r.json()["results"].([]any); !isList || len(res) != 0 || row["status"] != "success" {
		t.Fatalf("empty: %s row=%v", r, row)
	}
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func TestPhase10_Validation(t *testing.T) {
	e := newEnv(t)
	tn, tok := e.p10tenant("tvly-mock-ok-a")
	domains := func(n int) []string { return strings.Fields(strings.Repeat("a.example ", n)) }
	unsupported := []string{"max_tokens_per_page", "search_type", "search_language_filter", "latitude", "longitude",
		"snapshot_as_of", "last_updated_after_filter", "last_updated_before_filter", "display_server_time"}
	type invalid struct {
		body  J
		param string
	}
	cases := []invalid{
		{J{}, "query"},
		{J{"query": " \n"}, "query"},
		{J{"query": 1}, "query"},
		{J{"query": []string{"q"}}, "query"},
		{J{"query": "q", "max_results": 0}, "max_results"},
		{J{"query": "q", "max_results": 21}, "max_results"},
		{J{"query": "q", "max_results": 1.5}, "max_results"},
		{J{"query": "q", "country": ""}, "country"},
		{J{"query": "q", "country": "india"}, "country"},
		{J{"query": "q", "search_domain_filter": "a.example"}, "search_domain_filter"},
		{J{"query": "q", "search_domain_filter": []string{""}}, "search_domain_filter"},
		{J{"query": "q", "search_domain_filter": []string{"-"}}, "search_domain_filter"},
		{J{"query": "q", "search_domain_filter": []string{strings.Repeat("a", 254)}}, "search_domain_filter"},
		{J{"query": "q", "search_domain_filter": domains(201)}, "search_domain_filter"},
		{J{"query": "q", "search_after_date_filter": "2026-12-01"}, "search_after_date_filter"},
		{J{"query": "q", "search_before_date_filter": "02/30/2026"}, "search_before_date_filter"},
		{J{"query": "q", "search_after_date_filter": "12/02/2026", "search_before_date_filter": "12/01/2026"}, "search_before_date_filter"},
		{J{"query": "q", "search_recency_filter": "hour"}, "search_recency_filter"},
		{J{"query": "q", "search_recency_filter": "week", "search_after_date_filter": "12/01/2026"}, "search_recency_filter"},
		{J{"query": "q", "search_recency_filter": "week", "search_before_date_filter": "12/01/2026"}, "search_recency_filter"},
		{J{"query": "q", "include_raw_content": "yes"}, "include_raw_content"},
	}
	for _, f := range unsupported {
		cases = append(cases, invalid{J{"query": "q", f: 1}, f})
	}
	for _, c := range cases {
		r := tn.search(tok, c.body, nil)
		if j := assertErr(t, r, 400, "invalid_request_error", "invalid_parameter"); str(dig(j, "error", "param")) != c.param {
			t.Errorf("want param %q: %s", c.param, r)
		}
	}
	assertErr(t, tn.search(tok, `{"query":`, nil), 400, "invalid_request_error", "invalid_json")
	assertErr(t, tn.search(tok, J{"query": strings.Repeat("q", 20<<20)}, nil), 413, "invalid_request_error", "request_too_large")
	assertErr(t, tn.search("r0-sk-unknown", J{"query": "q"}, nil), 401, "authentication_error", "invalid_api_key")
	if n := e.tav.SearchCalls(""); n != 0 {
		t.Fatalf("invalid requests reached the provider %d times", n)
	}

	// The limits themselves are accepted.
	assertStatus(t, tn.search(tok, J{"query": "q", "max_results": 20, "search_domain_filter": domains(200),
		"search_after_date_filter": "12/01/2026", "search_before_date_filter": "12/01/2026"}, nil), 200)

	// null and unknown fields change nothing.
	assertStatus(t, tn.search(tok, J{"query": "q"}, nil), 200)
	plain := e.tavilyBody()
	body := J{"query": "q", "model": "x", "topic": "news"}
	for _, f := range append([]string{"max_results", "country", "search_domain_filter", "search_after_date_filter",
		"search_before_date_filter", "search_recency_filter", "include_raw_content"}, unsupported...) {
		body[f] = nil
	}
	assertStatus(t, tn.search(tok, body, nil), 200)
	if got := e.tavilyBody(); !sameJSON(got, plain) {
		t.Fatalf("null and unknown fields: upstream body %v, want %v", got, plain)
	}
	if n := e.tav.SearchCalls(""); n != 3 {
		t.Fatalf("%d searches, want 3", n)
	}
}

func TestPhase10_KeyFailover(t *testing.T) {
	e := newEnv(t)
	tn, tok := e.p10tenant("tvly-mock-432-a", "tvly-mock-ok-b")
	for i, want := range []string{"tavily/tav-a:error/insufficient_credits", "tavily/tav-a:skipped/insufficient_credits"} {
		r := tn.search(tok, J{"query": "city news"}, nil)
		assertStatus(t, r, 200)
		if r.header.Get("X-Router0-Key") != "tav-b" {
			t.Fatalf("request %d headers: %v", i, r.header)
		}
		row := tn.waitLog(r.header.Get("X-Router0-Request-Id"), 2)
		if got := trailOf(row); !eqStrings(got, []string{want, "tavily/tav-b:success"}) {
			t.Fatalf("request %d trail: %v", i, got)
		}
	}
	if a, b := e.tav.SearchCalls("tvly-mock-432-a"), e.tav.SearchCalls("tvly-mock-ok-b"); a != 1 || b != 2 {
		t.Fatalf("calls: A=%d (want 1), B=%d (want 2)", a, b)
	}
}

func TestPhase10_FinalErrors(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct {
		name      string
		keys      []string
		status    int
		typ, code string
		message   string // must be in the message
	}{
		{"432 and 433", []string{"tvly-mock-432-a", "tvly-mock-433-b"}, 402, "insufficient_credits", "insufficient_credits", "'web-search'"},
		{"429", []string{"tvly-mock-429-7-a"}, 429, "rate_limit_error", "rate_limited", "'web-search'"},
		{"429 and 432", []string{"tvly-mock-429-7-c", "tvly-mock-432-d"}, 429, "rate_limit_error", "rate_limited", "'web-search'"},
		{"400", []string{"tvly-mock-400-a"}, 400, "invalid_request_error", "upstream_rejected_request", "tavily: Invalid request: '[query]'"},
		{"422", []string{"tvly-mock-422-a"}, 400, "invalid_request_error", "upstream_rejected_request", "tavily: query: Input should be a valid string"},
		{"500", []string{"tvly-mock-500-a"}, 503, "upstream_error", "all_providers_failed", "'web-search'"},
	} {
		tn, tok := e.p10tenant(c.keys...)
		r := tn.search(tok, J{"query": "city news"}, nil)
		j := assertErr(t, r, c.status, c.typ, c.code)
		if msg := str(dig(j, "error", "message")); !strings.Contains(msg, c.message) || strings.Contains(msg, "city news") {
			t.Errorf("%s: message %q, want %q in it and no query", c.name, msg, c.message)
		}
		if n := len(list(dig(j, "error", "router0", "attempts"))); n != len(c.keys) {
			t.Errorf("%s: %d attempts: %s", c.name, n, r)
		}
		if want := map[bool]string{true: "7"}[c.status == 429]; r.header.Get("Retry-After") != want {
			t.Errorf("%s: Retry-After = %q, want %q", c.name, r.header.Get("Retry-After"), want)
		}
		noModelMessage(t, r)
	}

	// Tavily has no name for Antarctica: refused without a call.
	tn, tok := e.p10tenant("tvly-mock-ok-aq")
	r := tn.search(tok, J{"query": "city news", "country": "aq"}, nil)
	j := assertErr(t, r, 400, "invalid_request_error", "upstream_rejected_request")
	if !strings.Contains(str(dig(j, "error", "message")), "AQ") {
		t.Errorf("the message does not name the country code: %s", r)
	}
	noModelMessage(t, r)
	if n := e.tav.SearchCalls("tvly-mock-ok-aq"); n != 0 {
		t.Errorf("%d calls for a country Tavily has no name for", n)
	}
}

func TestPhase10_AuthErrorDisablesKey(t *testing.T) {
	e := newEnv(t)
	const key = "tvly-mock-ok-flip-a"
	tn, tok := e.p10tenant(key)
	tn.waitTavilyCheck() // so that only a search can find the key rejected
	e.tav.Alias(key, "tvly-mock-401-a")
	r := tn.search(tok, J{"query": "q"}, nil)
	assertErr(t, r, 503, "upstream_error", "all_providers_failed")
	noModelMessage(t, r)
	if got := trailOf(tn.waitLog(r.header.Get("X-Router0-Request-Id"), 1)); !eqStrings(got, []string{"tavily/tav-a:error/auth"}) {
		t.Fatalf("trail: %v", got)
	}
	if s := str(tn.keyByLabel("tav-a")["status"]); s != "error" {
		t.Fatalf("key status = %q, want error", s)
	}

	// The rejected key is not used again; another key serves.
	assertErr(t, tn.search(tok, J{"query": "q"}, nil), 404, "invalid_request_error", "search_not_configured")
	tn.addKey("tavily", "tvly-mock-ok-b", "tav-b")
	if r, _ := tn.searchOK(tok); r.header.Get("X-Router0-Key") != "tav-b" || r.header.Get("X-Router0-Attempts") != "1" {
		t.Fatalf("headers: %v", r.header)
	}
	if n := e.tav.SearchCalls(key); n != 1 {
		t.Fatalf("the rejected key was called %d times", n)
	}
}

func TestPhase10_NotConfigured(t *testing.T) {
	e := newEnv(t)
	tn, tok := e.p10tenant()
	tn.addKey("groq", "mock-ok-g", "groq-a") // no search provider
	r := tn.search(tok, J{"query": "q"}, nil)
	j := assertErr(t, r, 404, "invalid_request_error", "search_not_configured")
	if !strings.Contains(str(dig(j, "error", "message")), "Tavily key") || dig(j, "error", "param") != nil {
		t.Fatalf("no search key: %s", r)
	}
	noModelMessage(t, r)

	tn.addKey("tavily", "tvly-mock-ok-a", "tav-a")
	r = tn.search(tok, J{"query": "q"}, map[string]string{"X-Router0-Providers": "groq"})
	j = assertErr(t, r, 404, "invalid_request_error", "search_not_configured")
	if !strings.Contains(str(dig(j, "error", "message")), "X-Router0-Providers") {
		t.Fatalf("header without a search provider: %s", r)
	}
	noModelMessage(t, r)
	if n := e.tav.SearchCalls(""); n != 0 {
		t.Fatalf("%d provider calls", n)
	}
	assertStatus(t, tn.search(tok, J{"query": "q"}, nil), 200)
}

func TestPhase10_ProviderOrder(t *testing.T) {
	e := newEnv(t)
	tn, tok := e.p10tenant("tvly-mock-ok-a")
	tn.addKey("anthropic", "mock-ok-anth", "anth-a")
	assertStatus(t, tn.api("PUT", "/api/routing/priority", J{"providers": []string{"anthropic", "tavily"}}), 200)
	r, _ := tn.searchOK(tok)
	if r.header.Get("X-Router0-Provider") != "tavily" {
		t.Fatalf("org priority was used for search: %v", r.header)
	}

	r = tn.search(tok, J{"query": "q"}, map[string]string{"X-Router0-Providers": "tavily"})
	if assertStatus(t, r, 200); r.header.Get("X-Router0-Provider") != "tavily" {
		t.Fatalf("header override: %v", r.header)
	}
	assertErr(t, tn.search(tok, J{"query": "q"}, map[string]string{"X-Router0-Providers": "nope"}), 400, "invalid_request_error", "invalid_provider_override")
	if n := e.tav.SearchCalls(""); n != 2 {
		t.Fatalf("%d searches, want 2", n)
	}
}

func TestPhase10_Budgets(t *testing.T) {
	e := newEnv(t)

	// A token budget of $0.01 allows two searches of $0.008.
	tn, tok := e.p10tenant("tvly-mock-ok-token")
	_, tokID := tn.tokenIDByName("svc")
	assertStatus(t, tn.api("PATCH", "/api/tokens/"+tokID, J{"monthly_budget_usd": 0.01}), 200)
	tn.searchOK(tok)
	tn.searchOK(tok)
	assertErr(t, tn.search(tok, J{"query": "q"}, nil), 402, "insufficient_credits", "token_budget_exceeded")
	if n := e.tav.SearchCalls("tvly-mock-ok-token"); n != 2 {
		t.Fatalf("%d searches, want 2", n)
	}
	if got := num(tn.tokenByName("svc")["month_spend_usd"]); !near(got, 0.016) {
		t.Fatalf("token spend = %v, want 0.016", got)
	}

	// A key budget of $0.008 makes the second search skip that key.
	tn, tok = e.p10tenant("tvly-mock-ok-ka", "tvly-mock-ok-kb")
	assertStatus(t, tn.api("PATCH", "/api/keys/"+str(tn.keyByLabel("tav-a")["id"]), J{"monthly_budget_usd": 0.008}), 200)
	if r, _ := tn.searchOK(tok); r.header.Get("X-Router0-Key") != "tav-a" {
		t.Fatalf("first search: %v", r.header)
	}
	r, _ := tn.searchOK(tok)
	row := tn.waitLog(r.header.Get("X-Router0-Request-Id"), 2)
	if r.header.Get("X-Router0-Key") != "tav-b" || str(dig(row, "trail", 0, "skip_reason")) != "budget_exhausted" {
		t.Fatalf("second search: %v trail=%v", r.header, row["trail"])
	}
	if n := e.tav.SearchCalls("tvly-mock-ok-ka"); n != 1 {
		t.Fatalf("over-budget key called %d times, want 1", n)
	}
	if got := num(tn.keyByLabel("tav-a")["month_spend_usd"]); !near(got, 0.008) {
		t.Fatalf("key spend = %v, want 0.008", got)
	}
}

func TestPhase10_Allowlist(t *testing.T) {
	e := newEnv(t)
	tn, tok := e.p10tenant("tvly-mock-ok-a")
	_, tokID := tn.tokenIDByName("svc")
	assertStatus(t, tn.api("PATCH", "/api/tokens/"+tokID, J{"allowed_models": []string{"llama-3.3-70b"}}), 200)
	r := tn.search(tok, J{"query": "q"}, nil)
	if j := assertErr(t, r, 403, "invalid_request_error", "model_not_allowed"); dig(j, "error", "param") != nil ||
		!strings.Contains(str(dig(j, "error", "message")), "web-search") {
		t.Fatalf("not allowed: %s", r)
	}
	if n := e.tav.SearchCalls(""); n != 0 {
		t.Fatalf("%d provider calls", n)
	}
	assertStatus(t, tn.api("PATCH", "/api/tokens/"+tokID, J{"allowed_models": []string{"llama-3.3-70b", "web-search"}}), 200)
	assertStatus(t, tn.search(tok, J{"query": "q"}, nil), 200)
	// No alias can take the name that this allowlist entry stands for.
	assertErr(t, tn.api("POST", "/api/aliases", J{"alias": "Web-Search", "canonical_model": "llama-3.3-70b"}), 422, "invalid_request_error", "alias_reserved")
}

func TestPhase10_KindFilters(t *testing.T) {
	_, tn, tok := fixture(t, []string{"mock-ok-g"}, nil)
	tn.addKey("tavily", "tvly-mock-ok-a", "tav-a")
	_, search := tn.searchOK(tok)
	r := tn.chat(tok, chatOpts{})
	assertStatus(t, r, 200)
	chat := tn.waitLog(r.header.Get("X-Router0-Request-Id"), 1)

	for kind, id := range map[string]any{"search": search["request_id"], "chat": chat["request_id"]} {
		rows := list(tn.api("GET", "/api/requests?kind="+kind, nil).json()["requests"])
		if len(rows) != 1 || dig(rows[0], "request_id") != id || dig(rows[0], "kind") != kind {
			t.Fatalf("requests?kind=%s: %v", kind, rows)
		}
	}

	a := tn.api("GET", "/api/analytics?range=24h&kind=search", nil)
	assertStatus(t, a, 200)
	totals := dig(a.json(), "totals")
	if unpriced, ok := dig(totals, "unpriced_requests").(float64); !ok || unpriced != 0 ||
		num(dig(totals, "requests")) != 1 || !near(num(dig(totals, "estimated_cost_usd")), 0.008) {
		t.Fatalf("analytics kind=search: %v", totals)
	}
	byKind := map[string]float64{}
	for _, g := range list(dig(tn.api("GET", "/api/analytics?range=24h&group_by=kind", nil).json(), "breakdown", "kind")) {
		byKind[str(dig(g, "key"))] = num(dig(g, "requests"))
	}
	if len(byKind) != 2 || byKind["search"] != 1 || byKind["chat"] != 1 {
		t.Fatalf("group_by=kind: %v", byKind)
	}
}

func TestPhase10_NoContentStored(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logFile, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old); logFile.Close() })

	e := newEnv(t)
	const query, domain = "SENTINEL-QUERY-4b1e", "sentinel-domain-8c2f.example"
	// One request fails over past a 400 that echoes the query and domains and a
	// 422 that echoes the query as "input"; the other fails for good.
	tn, tok := e.p10tenant("tvly-mock-400-a", "tvly-mock-422-b", "tvly-mock-ok-c")
	body := J{"query": query, "include_raw_content": true, "search_domain_filter": []string{domain, "-x." + domain}}
	r := tn.search(tok, body, nil)
	assertStatus(t, r, 200)
	if !strings.Contains(string(r.body), mockprovider.TavilyResultText) {
		t.Fatalf("results expected in the response: %s", r)
	}
	tn.waitLog(r.header.Get("X-Router0-Request-Id"), 3)

	failing, failTok := e.p10tenant("tvly-mock-400-d")
	r = failing.search(failTok, body, nil)
	assertErr(t, r, 400, "invalid_request_error", "upstream_rejected_request")
	if b := strings.ToLower(string(r.body)); strings.Contains(b, "sentinel-query") || strings.Contains(b, "sentinel-domain") {
		t.Fatalf("the error repeats the query or a domain: %s", r)
	}
	failing.waitLog(r.header.Get("X-Router0-Request-Id"), 1)

	ctx := context.Background()
	orgs := []string{tn.orgID, failing.orgID}
	count := func(q string) (n int) {
		t.Helper()
		if err := e.pool.QueryRow(ctx, q, orgs).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for tbl, rows := range map[string]int{"request_metadata": 2, "request_attempts": 4} {
		if n := count(`SELECT count(*) FROM ` + tbl + ` t WHERE t.org_id::text = ANY($1)`); n != rows {
			t.Fatalf("%s: %d rows, want %d", tbl, n, rows)
		}
		if n := count(`SELECT count(*) FROM ` + tbl + ` t WHERE t.org_id::text = ANY($1) AND
			(t::text ILIKE '%sentinel-query%' OR t::text ILIKE '%sentinel-domain%' OR t::text ILIKE '%sentinel-result%')`); n != 0 {
			t.Fatalf("%s holds the query, a domain or results in %d rows", tbl, n)
		}
	}
	// Not vacuous: the echoing messages were stored, with the texts replaced.
	if n := count(`SELECT count(*) FROM request_attempts WHERE org_id::text = ANY($1) AND
		error_message LIKE '%''[query]'' on [[domain], [domain]]%'`); n != 2 {
		t.Fatalf("%d redacted messages, want 2", n)
	}

	logged, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(logged), "request_completed") {
		t.Fatalf("the log was not captured: %v", err)
	}
	for _, s := range []string{"sentinel-query", "sentinel-domain", "sentinel-result"} {
		if strings.Contains(strings.ToLower(string(logged)), s) {
			t.Fatalf("the log contains %q", s)
		}
	}
}

func TestPhase10_ChatUnaffected(t *testing.T) {
	e, tn, tok := fixture(t, []string{"mock-ok-g"}, nil)
	tn.waitCatalog("llama-3.1-8b", "groq")
	before := tn.v1ModelIDs(tok)

	const key = "tvly-mock-ok-a"
	id := tn.addKey("tavily", key, "tav-a")
	tn.waitTavilyCheck()
	if n := e.tav.UsageCalls(key); n != 1 {
		t.Fatalf("%d /usage calls after key add, want 1", n)
	}
	if after := tn.v1ModelIDs(tok); !eqStrings(before, after) {
		t.Fatalf("/v1/models changed: %v -> %v", before, after)
	}
	r := tn.chat(tok, chatOpts{})
	assertStatus(t, r, 200)
	if r.header.Get("X-Router0-Provider") != "groq" || r.header.Get("X-Router0-Attempts") != "1" {
		t.Fatalf("chat: %v", r.header)
	}

	// An unknown model re-lists the stale providers, but never Tavily.
	ageRefreshes(t, e, tn.orgID)
	groqCalls := e.groq.TotalModelCalls()
	assertErr(t, tn.chat(tok, chatOpts{model: "ghost-model-z"}), 404, "invalid_request_error", "model_not_found")
	if e.groq.TotalModelCalls() != groqCalls+1 {
		t.Fatal("the unknown model did not re-list groq")
	}
	if u, s := e.tav.UsageCalls(""), e.tav.SearchCalls(""); u != 1 || s != 0 {
		t.Fatalf("chat called Tavily: %d /usage (want 1), %d /search (want 0)", u, s)
	}

	// A key test makes exactly one call, with no refresh after it.
	r = tn.api("POST", "/api/keys/"+id+"/test", nil)
	assertStatus(t, r, 200)
	if str(r.json()["status"]) != "ok" {
		t.Fatalf("key test: %s", r)
	}
	time.Sleep(300 * time.Millisecond) // a refresh would run in the background
	if n := e.tav.UsageCalls(""); n != 2 {
		t.Fatalf("%d /usage calls after a key test, want 2", n)
	}
}
