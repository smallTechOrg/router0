package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zer0-router/zer0/internal/auth"
	"github.com/zer0-router/zer0/internal/keys"
	"github.com/zer0-router/zer0/internal/keystate"
	"github.com/zer0-router/zer0/internal/providers"
	"github.com/zer0-router/zer0/internal/routing"
	"github.com/zer0-router/zer0/internal/tokens"
)

const sentinelQuery = "SENTINEL-QUERY-4b1e"

// unsupportedFields are the fields of the common search API format that router0 refuses.
var unsupportedFields = []string{"max_tokens_per_page", "search_type", "search_language_filter", "latitude", "longitude",
	"snapshot_as_of", "last_updated_after_filter", "last_updated_before_filter", "display_server_time"}

// fakeSearch is a search provider registered in place of a real adapter.
type fakeSearch struct {
	fakeProv
	smu      sync.Mutex
	keys     []string
	searches []providers.SearchRequest
	timeout  time.Duration // time left on the last attempt's context
	search   func(key string) (*providers.SearchResponse, error)
}

func (f *fakeSearch) SearchModel() string { return f.name + "-mode" }
func (f *fakeSearch) Search(ctx context.Context, req *providers.SearchRequest, key string) (*providers.SearchResponse, error) {
	f.smu.Lock()
	f.keys = append(f.keys, key)
	f.searches = append(f.searches, *req)
	if dl, ok := ctx.Deadline(); ok {
		f.timeout = time.Until(dl)
	}
	f.smu.Unlock()
	if f.search == nil {
		return &providers.SearchResponse{}, nil
	}
	return f.search(key)
}

// blockedStates reports fixed key states by key id.
type blockedStates struct {
	memStates
	blocked map[string]keystate.State
}

func (b *blockedStates) CheckMany(ctx context.Context, p []keystate.KeyModel) (map[keystate.KeyModel]keystate.State, error) {
	out := map[keystate.KeyModel]keystate.State{}
	for _, km := range p {
		if st, ok := b.blocked[km.KeyID]; ok {
			out[km] = st
		}
	}
	return out, nil
}

type catalogMarks struct{ n int }

func (c *catalogMarks) MarkUnavailable(ctx context.Context, org, provider, model string) error {
	c.n++
	return nil
}

// policyDB answers the budget guard's query with a fixed token policy.
type policyDB struct {
	budget  *float64
	spend   int64
	allowed []string
}

func (p policyDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row { return p }
func (p policyDB) Scan(dest ...any) error {
	*(dest[0].(**float64)) = p.budget
	*(dest[1].(*int64)) = p.spend
	*(dest[2].(*[]string)) = p.allowed
	return nil
}

type searchRig struct {
	rig
	tavily, anthropic *fakeSearch
	states            *blockedStates
	catalog           *catalogMarks
	logs              *bytes.Buffer // slog output at debug level
}

func replaceProvider(t *testing.T, p providers.Provider) {
	t.Helper()
	if old, err := providers.Get(p.Name()); err == nil {
		t.Cleanup(func() { providers.Register(old) })
	}
	providers.Register(p)
}

// newSearchRig serves /v1/search with two keys on tavily (t1, t2) and one on
// anthropic (c1), both faked as search providers, unless ks says otherwise.
func newSearchRig(t *testing.T, ks stubKeys, policy *policyDB) *searchRig {
	t.Helper()
	r := &searchRig{
		tavily:    &fakeSearch{fakeProv: fakeProv{name: "tavily"}},
		anthropic: &fakeSearch{fakeProv: fakeProv{name: "anthropic"}},
		states:    &blockedStates{}, catalog: &catalogMarks{}, logs: &bytes.Buffer{},
	}
	replaceProvider(t, r.tavily)
	replaceProvider(t, r.anthropic)
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	if ks == nil {
		ks = stubKeys{"tavily": {pkey("kt1", "t1"), pkey("kt2", "t2")}, "anthropic": {pkey("kc1", "c1")}}
	}
	cfg := InferenceConfig{
		Resolver: stubResolver{},
		Priority: stubOrder{"anthropic", "tavily"}, // chat order: must not matter
		Keys:     ks,
		Executor: routing.NewExecutor(routing.Config{States: r.states, Catalog: r.catalog, MaxAttempts: 8, AttemptTimeout: 120 * time.Second}),
		Decrypt:  func(k *keys.ProviderKey) (string, error) { return string(k.Ciphertext), nil },
	}
	if policy != nil {
		cfg.TokenBudgets = tokens.NewBudgetGuard(*policy, 0)
	}
	r.srv = httptest.NewServer(auth.ServiceTokenMiddleware(verifier{})(http.HandlerFunc(NewInferenceHandler(cfg).Search)))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *searchRig) calls() int { return len(r.tavily.keys) + len(r.anthropic.keys) }

// completed returns the request_completed log lines; Close waits for handlers.
func (r *searchRig) completed() string {
	r.srv.Close()
	var out []string
	for _, l := range strings.Split(r.logs.String(), "\n") {
		if strings.Contains(l, `"request_completed"`) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

func errorOf(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	e, ok := decode(t, resp)["error"].(map[string]any)
	if !ok {
		t.Fatalf("status %d: no error object", resp.StatusCode)
	}
	if msg := strings.ToLower(e["message"].(string)); strings.Contains(msg, "model") && e["code"] != "model_not_allowed" {
		t.Errorf("message mentions a model: %s", msg)
	}
	return e
}

func ptr[T any](v T) *T { return &v }

func TestSearch_Success(t *testing.T) {
	r := newSearchRig(t, nil, nil)
	ist := time.FixedZone("IST", 5*3600+1800)
	r.tavily.search = func(string) (*providers.SearchResponse, error) {
		return &providers.SearchResponse{Credits: ptr(1.0), Results: []providers.SearchResult{
			{URL: "https://example.com/a", Title: "A", Snippet: ptr("sa"), Date: ptr(time.Date(2026, 12, 29, 2, 0, 0, 0, ist)), RawContent: ptr("full")},
			{URL: "https://example.org/b", Title: "B"},
		}}, nil
	}

	resp := r.post(t, `{"query":" `+sentinelQuery+` ","ignored":1}`, nil)
	h, m := resp.Header, decode(t, resp)
	want := map[string]any{"object": "search", "id": h.Get("X-Router0-Request-Id"), "results": []any{
		map[string]any{"url": "https://example.com/a", "title": "A", "snippet": "sa", "date": "2026-12-28"}, // the day in UTC
		map[string]any{"url": "https://example.org/b", "title": "B", "snippet": nil, "date": nil},
	}}
	if resp.StatusCode != 200 || !reflect.DeepEqual(m, want) {
		t.Fatalf("%d %v", resp.StatusCode, m)
	}
	if h.Get("X-Router0-Provider") != "tavily" || h.Get("X-Router0-Model") != "tavily-mode" || h.Get("X-Router0-Key") != "t1" ||
		h.Get("X-Router0-Canonical-Model") != "web-search" || h.Get("X-Router0-Attempts") != "1" || !strings.HasPrefix(h.Get("X-Router0-Request-Id"), "r0-") {
		t.Fatalf("headers %v", h)
	}
	if got := r.tavily.searches[0]; !reflect.DeepEqual(got, providers.SearchRequest{Query: sentinelQuery, MaxResults: 10}) {
		t.Fatalf("defaults: %+v", got)
	}
	if r.tavily.timeout > 30*time.Second || r.tavily.timeout < 25*time.Second {
		t.Fatalf("attempt timeout %v, want 30s", r.tavily.timeout)
	}

	resp = r.post(t, `{"query":"q","include_raw_content":true}`, nil)
	res := decode(t, resp)["results"].([]any)
	first, second := res[0].(map[string]any), res[1].(map[string]any)
	if v, has := second["raw_content"]; first["raw_content"] != "full" || !has || v != nil {
		t.Fatalf("raw_content: %v", res)
	}

	line := r.completed()
	for _, s := range []string{`"kind":"search"`, `"canonical_model":"web-search"`, `"provider_model_id":"tavily-mode"`,
		`"cost_usd":0.008`, `"cost_source":"table"`, `"input_tokens":0`, `"output_tokens":0`} {
		if strings.Count(line, s) != 2 {
			t.Errorf("log lines lack %s: %s", s, line)
		}
	}
	if strings.Contains(r.logs.String(), sentinelQuery) {
		t.Error("query logged")
	}
}

func TestSearch_NoResultsIsAnEmptyArray(t *testing.T) {
	r := newSearchRig(t, nil, nil)
	resp := r.post(t, `{"query":"q"}`, nil)
	m := decode(t, resp)
	if res, ok := m["results"].([]any); resp.StatusCode != 200 || !ok || len(res) != 0 {
		t.Fatalf("%d %v", resp.StatusCode, m)
	}
	if !strings.Contains(r.completed(), `"status":"success"`) {
		t.Error("not logged as success")
	}
}

func TestSearch_ForwardsOptions(t *testing.T) {
	r := newSearchRig(t, nil, nil)
	nulls := `{"query":"q"`
	for _, f := range append([]string{"max_results", "country", "search_domain_filter", "search_after_date_filter",
		"search_before_date_filter", "search_recency_filter", "include_raw_content"}, unsupportedFields...) {
		nulls += `,"` + f + `":null`
	}
	for _, c := range []struct {
		body string
		want providers.SearchRequest
	}{
		{`{"query":"q","max_results":20,"country":"in","search_domain_filter":["a.com","-b.com"],
			"search_after_date_filter":"12/01/2026","search_before_date_filter":"12/01/2026","include_raw_content":true}`,
			providers.SearchRequest{Query: "q", MaxResults: 20, Country: "IN", AfterDate: "2026-12-01", BeforeDate: "2026-12-01",
				DomainFilter: []string{"a.com", "-b.com"}, IncludeRawContent: true}},
		{`{"query":"q","max_results":1,"country":"IN"}`, providers.SearchRequest{Query: "q", MaxResults: 1, Country: "IN"}},
		{`{"query":"q","search_recency_filter":"day"}`, providers.SearchRequest{Query: "q", MaxResults: 10, Recency: "day"}},
		{`{"query":"q","search_recency_filter":"week"}`, providers.SearchRequest{Query: "q", MaxResults: 10, Recency: "week"}},
		{`{"query":"q","search_recency_filter":"month"}`, providers.SearchRequest{Query: "q", MaxResults: 10, Recency: "month"}},
		{`{"query":"q","search_recency_filter":"year"}`, providers.SearchRequest{Query: "q", MaxResults: 10, Recency: "year"}},
		{nulls + `}`, providers.SearchRequest{Query: "q", MaxResults: 10}},
		{`{"query":"q","model":"x","topic":"news"}`, providers.SearchRequest{Query: "q", MaxResults: 10}}, // unknown fields
	} {
		resp := r.post(t, c.body, nil)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d", c.body, resp.StatusCode)
		}
		if got := r.tavily.searches[len(r.tavily.searches)-1]; !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s\n got %+v\nwant %+v", c.body, got, c.want)
		}
	}
}

func TestSearch_Validation(t *testing.T) {
	r := newSearchRig(t, nil, nil)
	domains := func(n int) string { return `["a.com"` + strings.Repeat(`,"-a.com"`, n-1) + `]` }
	bad := []struct{ body, param string }{
		{`{}`, "query"}, {`null`, "query"},
		{`{"query":null}`, "query"}, {`{"query":""}`, "query"}, {`{"query":" \n\t"}`, "query"},
		{`{"query":5}`, "query"}, {`{"query":["` + sentinelQuery + `"]}`, "query"},
	}
	fields := []struct{ field, param string }{
		{`"max_results":"5"`, "max_results"}, {`"max_results":2.5`, "max_results"}, {`"max_results":0`, "max_results"},
		{`"max_results":21`, "max_results"}, {`"max_results":-1`, "max_results"}, {`"max_results":99999999999999999999`, "max_results"},
		{`"country":1`, "country"}, {`"country":""`, "country"}, {`"country":"india"`, "country"}, {`"country":"I"`, "country"},
		{`"country":"I1"`, "country"}, {`"country":" IN"`, "country"}, {`"country":"\u00e9"`, "country"},
		{`"country":"\u0131n"`, "country"}, {`"country":"` + sentinelQuery + `"`, "country"},
		{`"search_domain_filter":"a.com"`, "search_domain_filter"}, {`"search_domain_filter":{}`, "search_domain_filter"},
		{`"search_domain_filter":[1]`, "search_domain_filter"}, {`"search_domain_filter":[null]`, "search_domain_filter"},
		{`"search_domain_filter":["a.com",""]`, "search_domain_filter"}, {`"search_domain_filter":["-"]`, "search_domain_filter"},
		{`"search_domain_filter":["` + sentinelQuery + `","-"]`, "search_domain_filter"},
		{`"search_domain_filter":["` + sentinelQuery + strings.Repeat("a", 254-len(sentinelQuery)) + `"]`, "search_domain_filter"},
		{`"search_domain_filter":` + domains(201), "search_domain_filter"},
		{`"search_after_date_filter":"2026-12-01"`, "search_after_date_filter"}, {`"search_after_date_filter":"13/01/2026"`, "search_after_date_filter"},
		{`"search_after_date_filter":"1/2/2026"`, "search_after_date_filter"}, {`"search_after_date_filter":"12/01/26"`, "search_after_date_filter"},
		{`"search_after_date_filter":""`, "search_after_date_filter"}, {`"search_after_date_filter":20261201`, "search_after_date_filter"},
		{`"search_after_date_filter":"` + sentinelQuery + `"`, "search_after_date_filter"},
		{`"search_before_date_filter":"02/30/2026"`, "search_before_date_filter"}, {`"search_before_date_filter":"12/01/2026 "`, "search_before_date_filter"},
		{`"search_after_date_filter":"12/02/2026","search_before_date_filter":"12/01/2026"`, "search_before_date_filter"},
		{`"search_after_date_filter":"01/01/2026","search_before_date_filter":"12/31/2025"`, "search_before_date_filter"},
		{`"search_recency_filter":"hour"`, "search_recency_filter"}, {`"search_recency_filter":"Week"`, "search_recency_filter"},
		{`"search_recency_filter":""`, "search_recency_filter"}, {`"search_recency_filter":7`, "search_recency_filter"},
		{`"search_recency_filter":"` + sentinelQuery + `"`, "search_recency_filter"},
		{`"search_recency_filter":"week","search_after_date_filter":"12/01/2026"`, "search_recency_filter"},
		{`"search_recency_filter":"week","search_before_date_filter":"12/01/2026"`, "search_recency_filter"},
		{`"include_raw_content":"yes"`, "include_raw_content"}, {`"include_raw_content":1`, "include_raw_content"},
	}
	for _, f := range unsupportedFields {
		fields = append(fields, struct{ field, param string }{`"` + f + `":"` + sentinelQuery + `"`, f},
			struct{ field, param string }{`"` + f + `":false`, f})
	}
	for _, c := range fields {
		bad = append(bad, struct{ body, param string }{`{"query":"q",` + c.field + `}`, c.param})
	}
	for _, c := range bad {
		resp := r.post(t, c.body, nil)
		e := errorOf(t, resp)
		if resp.StatusCode != 400 || e["type"] != "invalid_request_error" || e["code"] != "invalid_parameter" || e["param"] != c.param {
			t.Errorf("%.80s: %d %v", c.body, resp.StatusCode, e)
		}
		if strings.Contains(e["message"].(string), sentinelQuery) {
			t.Errorf("%.80s: the message repeats the value: %v", c.body, e["message"])
		}
	}
	for body, want := range map[string]string{
		`{"query":["a","b"]}`:                          "send one query per request",
		`{"query":"q","search_recency_filter":"hour"}`: `no provider here supports "hour"`,
	} {
		if e := errorOf(t, r.post(t, body, nil)); !strings.Contains(e["message"].(string), want) {
			t.Errorf("%s: message %q, want %q in it", body, e["message"], want)
		}
	}
	for _, body := range []string{``, `{`, `[]`, `"q"`, `{"query":"q"} x`} {
		resp := r.post(t, body, nil)
		if e := errorOf(t, resp); resp.StatusCode != 400 || e["code"] != "invalid_json" || e["param"] != nil {
			t.Errorf("%s: %d %v", body, resp.StatusCode, e)
		}
	}
	resp := r.post(t, `{"query":"`+strings.Repeat("a", maxRequestBody)+`"}`, nil)
	if e := errorOf(t, resp); resp.StatusCode != 413 || e["code"] != "request_too_large" {
		t.Errorf("too large: %d %v", resp.StatusCode, e)
	}
	resp = r.post(t, `{"query":"q"}`, map[string]string{providersHeader: "nosuch"})
	if e := errorOf(t, resp); resp.StatusCode != 400 || e["code"] != "invalid_provider_override" {
		t.Errorf("override: %d %v", resp.StatusCode, e)
	}
	if n := r.calls(); n != 0 {
		t.Errorf("%d provider calls", n)
	}
	if l := r.completed(); l != "" {
		t.Errorf("validation failures logged: %s", l)
	}

	// The limits themselves are allowed; they count characters, not bytes.
	r = newSearchRig(t, nil, nil)
	for _, list := range []string{domains(200), `["` + strings.Repeat("\u00e9", 253) + `"]`} {
		resp = r.post(t, `{"query":"q","search_domain_filter":`+list+`}`, nil)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("domain limits: %d", resp.StatusCode)
		}
	}
}

func TestSearch_FailoverOrderAndOverride(t *testing.T) {
	r := newSearchRig(t, nil, nil)
	r.tavily.search = func(key string) (*providers.SearchResponse, error) {
		return nil, pe(providers.ErrorClassInsufficientCredit, 432, 0)
	}
	resp := r.post(t, `{"query":"q"}`, nil)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("X-Router0-Provider") != "anthropic" || resp.Header.Get("X-Router0-Attempts") != "3" ||
		!slices.Equal(r.tavily.keys, []string{"t1", "t2"}) {
		t.Fatalf("%d %v keys %v", resp.StatusCode, resp.Header, r.tavily.keys)
	}
	if !slices.Equal(r.states.marks, []string{"kt1:insufficient_credits", "kt2:insufficient_credits"}) {
		t.Fatalf("marks %v", r.states.marks)
	}

	resp = r.post(t, `{"query":"q"}`, map[string]string{providersHeader: "anthropic"})
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("X-Router0-Attempts") != "1" || len(r.tavily.keys) != 2 {
		t.Fatalf("override: %d %v", resp.StatusCode, resp.Header)
	}
}

func TestSearch_BlockedKeyIsSkipped(t *testing.T) {
	r := newSearchRig(t, nil, nil)
	r.states.blocked = map[string]keystate.State{"kt1": {Blocked: true, Reason: keystate.ReasonBudgetExhausted}}
	resp := r.post(t, `{"query":"q"}`, nil)
	resp.Body.Close()
	if resp.StatusCode != 200 || !slices.Equal(r.tavily.keys, []string{"t2"}) || resp.Header.Get("X-Router0-Attempts") != "2" {
		t.Fatalf("%d keys %v %v", resp.StatusCode, r.tavily.keys, resp.Header)
	}
}

func TestSearch_FinalErrors(t *testing.T) {
	for _, c := range []struct {
		name       string
		err        error
		status     int
		code       string
		class      string
		retryAfter string
	}{
		{"credits", pe(providers.ErrorClassInsufficientCredit, 432, 0), 402, "insufficient_credits", "insufficient_credits", ""},
		{"rate limit", pe(providers.ErrorClassRateLimit, 429, 7*time.Second), 429, "rate_limited", "rate_limit", "7"},
		{"bad request", &providers.ProviderError{Class: providers.ErrorClassBadRequest, HTTP: 400, Message: "Invalid query"}, 400, "upstream_rejected_request", "bad_request", ""},
		{"model unavailable", fmt.Errorf("wrapped: %w", pe(providers.ErrorClassModelUnavailable, 404, 0)), 503, "all_providers_failed", "transient", ""},
		{"other error", errors.New("boom " + sentinelQuery), 503, "all_providers_failed", "transient", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSearchRig(t, stubKeys{"tavily": {pkey("kt1", "t1")}}, nil)
			r.tavily.search = func(string) (*providers.SearchResponse, error) { return nil, c.err }
			resp := r.post(t, `{"query":"`+sentinelQuery+`"}`, nil)
			e := errorOf(t, resp)
			if resp.StatusCode != c.status || e["code"] != c.code || e["param"] != nil || resp.Header.Get("Retry-After") != c.retryAfter {
				t.Fatalf("%d %v", resp.StatusCode, e)
			}
			if msg := e["message"].(string); c.status != 400 && !strings.Contains(msg, "'web-search'") {
				t.Errorf("message %q", msg)
			}
			trail := e["router0"].(map[string]any)["attempts"].([]any)
			if len(trail) != 1 || trail[0].(map[string]any)["class"] != c.class {
				t.Errorf("trail %v", trail)
			}
			if c.name == "model unavailable" && (r.catalog.n != 0 || !strings.Contains(r.logs.String(), `"code":"c"`)) {
				t.Errorf("catalog marks %d, logs %s", r.catalog.n, r.logs)
			}
			if l := r.completed(); strings.Count(l, "request_completed") != 1 || !strings.Contains(l, `"kind":"search"`) {
				t.Errorf("log %s", l)
			}
			if strings.Contains(r.logs.String(), sentinelQuery) {
				t.Error("query logged")
			}
		})
	}
}

func TestSearch_NotConfigured(t *testing.T) {
	r := newSearchRig(t, stubKeys{"groq": {pkey("kg", "g")}}, nil)
	resp := r.post(t, `{"query":"q"}`, nil)
	e := errorOf(t, resp)
	if resp.StatusCode != 404 || e["type"] != "invalid_request_error" || e["code"] != "search_not_configured" || e["param"] != nil ||
		e["message"] != "Web search is not set up for this organization: an org owner/admin can add a Tavily key on the Provider Keys page." {
		t.Fatalf("%d %v", resp.StatusCode, e)
	}

	r = newSearchRig(t, nil, nil)
	resp = r.post(t, `{"query":"q"}`, map[string]string{providersHeader: "groq"})
	e = errorOf(t, resp)
	if resp.StatusCode != 404 || e["code"] != "search_not_configured" || !strings.Contains(e["message"].(string), providersHeader) || r.calls() != 0 {
		t.Fatalf("%d %v", resp.StatusCode, e)
	}
}

func TestSearch_TokenPolicy(t *testing.T) {
	spent := int64(math.Round(0.01 * 1e6))
	for _, c := range []struct {
		name   string
		policy policyDB
		status int
		code   string
	}{
		{"not allowed", policyDB{allowed: []string{"llama-3.3-70b"}}, 403, "model_not_allowed"},
		{"allowed", policyDB{allowed: []string{"llama-3.3-70b", "web-search"}}, 200, ""},
		{"no allowlist", policyDB{}, 200, ""},
		{"over budget", policyDB{budget: ptr(0.01), spend: spent}, 402, "token_budget_exceeded"},
		{"budget before allowlist", policyDB{budget: ptr(0.01), spend: spent, allowed: []string{"x"}}, 402, "token_budget_exceeded"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newSearchRig(t, nil, &c.policy)
			resp := r.post(t, `{"query":"q"}`, nil)
			if c.status == 200 {
				resp.Body.Close()
				if resp.StatusCode != 200 {
					t.Fatalf("status %d", resp.StatusCode)
				}
				return
			}
			e := errorOf(t, resp)
			if resp.StatusCode != c.status || e["code"] != c.code || e["param"] != nil || r.calls() != 0 {
				t.Fatalf("%d %v", resp.StatusCode, e)
			}
			if c.status == 403 && e["message"] != `This service token may not use web search. An org owner/admin can add "web-search" to its allowed models on the Tokens page.` {
				t.Errorf("message %v", e["message"])
			}
			if !strings.Contains(r.completed(), `"error_code":"`+c.code+`"`) {
				t.Error("not logged")
			}
		})
	}
}
