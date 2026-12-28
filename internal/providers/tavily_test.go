package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zer0-router/zer0/internal/testutil/mockprovider"
)

const tavilySentinel = "SENTINEL-QUERY-4b1e"

func tavilyFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "tavily", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// tavilyServer points the adapter at a mock that always gives one answer.
func tavilyServer(t *testing.T, status int, hdr map[string]string, body string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for k, v := range hdr {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("TAVILY_BASE_URL", srv.URL)
}

func tavilySearch(t *testing.T, req *SearchRequest) (*SearchResponse, *ProviderError) {
	t.Helper()
	resp, err := (&TavilyProvider{}).Search(context.Background(), req, "tvly-k")
	if err == nil {
		return resp, nil
	}
	var pe *ProviderError
	if !errors.As(err, &pe) {
		t.Fatalf("want *ProviderError, got %T %v", err, err)
	}
	return nil, pe
}

func TestTavilyCapabilities(t *testing.T) {
	if !SupportsSearch("tavily") || SupportsSearch("groq") || SupportsSearch("nope") {
		t.Error("SupportsSearch: want tavily only")
	}
	if ServesModels("tavily") || !ServesModels("groq") || !ServesModels("gemini") || !ServesModels("nope") {
		t.Error("ServesModels: want false for tavily only")
	}
	p, err := Get("tavily")
	if err != nil {
		t.Fatal(err)
	}
	if m := p.(Searcher).SearchModel(); m != "search-basic" {
		t.Errorf("SearchModel = %q", m)
	}
	if len(p.DefaultModels()) != 0 {
		t.Errorf("DefaultModels = %v", p.DefaultModels())
	}
}

func TestTavilyRequestBody(t *testing.T) {
	cases := []struct {
		golden string
		req    SearchRequest
	}{
		{"request_minimal.golden.json", SearchRequest{Query: "Bengaluru metro", MaxResults: 10}},
		{"request_full.golden.json", SearchRequest{
			Query: `Bengaluru "metro" <line>`, MaxResults: 5, Country: "IN",
			AfterDate: "2026-12-01", BeforeDate: "2026-12-28",
			DomainFilter:      []string{"-example.com", "thehindu.com", "-example.org"},
			IncludeRawContent: true,
		}},
		{"request_recency.golden.json", SearchRequest{Query: "Bengaluru metro", MaxResults: 10, Recency: "week"}},
	}
	for _, c := range cases {
		t.Run(c.golden, func(t *testing.T) {
			var got map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/search" {
					t.Errorf("%s %s", r.Method, r.URL.Path)
				}
				if a := r.Header.Get("Authorization"); a != "Bearer tvly-k" {
					t.Errorf("Authorization = %q", a)
				}
				if ct := r.Header.Get("Content-Type"); ct != "application/json" {
					t.Errorf("Content-Type = %q", ct)
				}
				b, _ := io.ReadAll(r.Body)
				if err := json.Unmarshal(b, &got); err != nil {
					t.Error(err)
				}
				fmt.Fprint(w, `{"results":[]}`)
			}))
			defer srv.Close()
			t.Setenv("TAVILY_BASE_URL", srv.URL+"/")
			if _, pe := tavilySearch(t, &c.req); pe != nil {
				t.Fatal(pe)
			}
			var want map[string]any
			if err := json.Unmarshal([]byte(tavilyFixture(t, c.golden)), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("body\n got %v\nwant %v", got, want)
			}
		})
	}
}

// Every name in Tavily's list has exactly one code, and there are no others.
func TestTavilyCountries(t *testing.T) {
	codes := map[string]string{}
	for code, name := range tavilyCountries {
		if len(code) != 2 || code != strings.ToUpper(code) {
			t.Errorf("code %q", code)
		}
		if codes[name] != "" {
			t.Errorf("%q has the codes %s and %s", name, codes[name], code)
		}
		codes[name] = code
	}
	for _, name := range mockprovider.TavilyCountries {
		if codes[name] == "" {
			t.Errorf("%q has no code", name)
		}
		delete(codes, name)
	}
	if len(codes) != 0 {
		t.Errorf("not in Tavily's list: %v", codes)
	}
	if tavilyCountries["IN"] != "india" || tavilyCountries["CG"] != "congo" || tavilyCountries["CD"] != "" {
		t.Errorf("IN %q, CG %q, CD %q", tavilyCountries["IN"], tavilyCountries["CG"], tavilyCountries["CD"])
	}
}

func TestTavilyRefusesWithoutCall(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"results":[]}`)
	}))
	defer srv.Close()
	t.Setenv("TAVILY_BASE_URL", srv.URL)
	excluded := func(n int) []string { return strings.Fields(strings.Repeat("-a.example ", n)) }
	for _, c := range []struct {
		req     SearchRequest
		message string // must be in the message
	}{
		{SearchRequest{Query: "q", Country: "AQ"}, "AQ"},
		{SearchRequest{Query: "q", DomainFilter: excluded(151)}, "150"},
	} {
		_, pe := tavilySearch(t, &c.req)
		if pe == nil || pe.Class != ErrorClassBadRequest || !strings.Contains(pe.Message, c.message) {
			t.Errorf("got %+v, want bad_request with %q", pe, c.message)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("%d network calls", n)
	}
	// Only exclusions count towards the limit.
	if _, pe := tavilySearch(t, &SearchRequest{Query: "q", DomainFilter: append(excluded(150), "b.example")}); pe != nil || calls.Load() != 1 {
		t.Fatalf("150 exclusions: %v (%d calls)", pe, calls.Load())
	}
}

func TestTavilyResults(t *testing.T) {
	tavilyServer(t, 200, nil, tavilyFixture(t, "search_response.json"))
	at := time.Date(2025, 3, 11, 17, 0, 0, 0, time.UTC)
	day := time.Date(2025, 3, 11, 0, 0, 0, 0, time.UTC)
	s := func(v string) *string { return &v }
	want := []SearchResult{
		{URL: "https://example.com/a", Title: "HTTP date", Snippet: s("Snippet A"), Date: &at, RawContent: s("# Page A")},
		{URL: "https://example.com/b", Title: "RFC 3339", Snippet: s("Snippet B"), Date: &at},
		{URL: "https://example.com/c", Title: "Day only", Snippet: s("Snippet C"), Date: &day},
		{URL: "https://example.com/d", Title: "Unparseable"},
		{URL: "https://example.com/e", Title: "Not a string", Snippet: s("Snippet E")},
		{URL: "https://example.com/f", Title: "No date", Snippet: s("Snippet F")},
	}
	resp, pe := tavilySearch(t, &SearchRequest{Query: "q", IncludeRawContent: true})
	if pe != nil {
		t.Fatal(pe)
	}
	if !reflect.DeepEqual(resp.Results, want) {
		t.Fatalf("results\n got %+v\nwant %+v", resp.Results, want)
	}
	if resp.Credits == nil || *resp.Credits != 1 || resp.Usage != (Usage{}) {
		t.Fatalf("credits %v usage %+v", resp.Credits, resp.Usage)
	}

	resp, _ = tavilySearch(t, &SearchRequest{Query: "q"})
	for _, r := range resp.Results {
		if r.RawContent != nil {
			t.Fatalf("raw content without IncludeRawContent: %+v", r)
		}
	}
}

func TestTavilyEmptyAndMissingUsage(t *testing.T) {
	for _, body := range []string{`{"results":[]}`, `{"results":[],"usage":null}`, `{"results":[],"usage":{}}`} {
		tavilyServer(t, 200, nil, body)
		resp, pe := tavilySearch(t, &SearchRequest{Query: "q"})
		if pe != nil {
			t.Fatalf("%s: %v", body, pe)
		}
		if resp.Results == nil || len(resp.Results) != 0 || resp.Credits != nil {
			t.Fatalf("%s: %+v", body, resp)
		}
	}
}

func TestTavilyInvalidResponse(t *testing.T) {
	for _, body := range []string{"", "<html>gateway</html>", `{"query":"q"}`, `{"results":null}`, `{"results":{}}`, `[]`, `{"results":[{"url":"https://exa`} {
		tavilyServer(t, 200, nil, body)
		_, pe := tavilySearch(t, &SearchRequest{Query: "q"})
		if pe == nil || pe.Class != ErrorClassTransient || pe.Code != "invalid_response" {
			t.Errorf("%q: got %+v", body, pe)
		}
	}
}

func TestTavilyClassify(t *testing.T) {
	detail := func(msg string) string { return `{"detail":{"error":"` + msg + `"}}` }
	cases := []struct {
		name   string
		status int
		retry  string
		body   string
		want   ProviderError
	}{
		{"400", 400, "", detail("Invalid query."), ProviderError{Class: ErrorClassBadRequest, Message: "Invalid query."}},
		{"401", 401, "", detail("Unauthorized: missing or invalid API key."), ProviderError{Class: ErrorClassAuth, Message: "Unauthorized: missing or invalid API key."}},
		{"404", 404, "", `{"detail":"Not Found"}`, ProviderError{Class: ErrorClassTransient, Message: "Not Found"}},
		{"422", 422, "", tavilyFixture(t, "error_422.json"), ProviderError{Class: ErrorClassBadRequest, Code: "string_type", Message: "include_domains.0: Input should be a valid string"}},
		{"422 empty", 422, "", `{"detail":[]}`, ProviderError{Class: ErrorClassBadRequest, Message: "Unprocessable Entity"}},
		{"429", 429, "7", detail("Slow down."), ProviderError{Class: ErrorClassRateLimit, RetryAfter: 7 * time.Second, Message: "Slow down."}},
		{"429 no header", 429, "", detail("Slow down."), ProviderError{Class: ErrorClassRateLimit, RetryAfter: 30 * time.Second, Message: "Slow down."}},
		{"432", 432, "", detail("Plan limit."), ProviderError{Class: ErrorClassInsufficientCredit, Code: "tavily_432", Message: "Plan limit."}},
		{"433", 433, "", detail("PayGo limit."), ProviderError{Class: ErrorClassInsufficientCredit, Code: "tavily_433", Message: "PayGo limit."}},
		{"433 no body", 433, "", "", ProviderError{Class: ErrorClassInsufficientCredit, Code: "tavily_433", Message: "provider error"}},
		{"434", 434, "", detail("Flex tier."), ProviderError{Class: ErrorClassTransient, Code: "tavily_434", Message: "Flex tier."}},
		{"500", 500, "", detail("Internal Server Error"), ProviderError{Class: ErrorClassTransient, Message: "Internal Server Error"}},
		{"503 html", 503, "", "<html>SENTINEL-BODY</html>", ProviderError{Class: ErrorClassTransient, Message: "Service Unavailable"}},
		{"403 generic", 403, "", detail("Forbidden."), ProviderError{Class: ErrorClassAuth, Message: "Forbidden."}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.want.HTTP = c.status
			h := http.Header{}
			if c.retry != "" {
				h.Set("Retry-After", c.retry)
			}
			if got := (&TavilyProvider{}).Classify(c.status, h, []byte(c.body)); *got != c.want {
				t.Fatalf("Classify\n got %+v\nwant %+v", *got, c.want)
			}
			tavilyServer(t, c.status, map[string]string{"Retry-After": c.retry}, c.body)
			_, pe := tavilySearch(t, &SearchRequest{Query: "unrelated query"})
			if pe == nil || *pe != c.want {
				t.Fatalf("Search\n got %+v\nwant %+v", pe, c.want)
			}
		})
	}
}

func TestTavilyErrorHidesQuery(t *testing.T) {
	asJSON := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	cases := []struct{ name, query, message, want string }{
		{"as sent", tavilySentinel, "Bad query: " + tavilySentinel + ".", "Bad query: [query]."},
		{"twice", tavilySentinel, tavilySentinel + " and " + tavilySentinel, "[query] and [query]"},
		{"other case", tavilySentinel, "Bad query: sentinel-query-4B1E", "Bad query: [query]"},
		{"trimmed and collapsed", "  city \n news ", "Bad query: 'city news'", "Bad query: '[query]'"},
		{"no-break space", "city\u00a0news", `Bad query: 'city\xa0news'`, "Bad query: '[query]'"},
		{"JSON", "say \"hi\" & <go>\nnow", "Got " + asJSON("say \"hi\" & <go>\nnow"), `Got "[query]"`},
		{"Python repr", `it's a "c:\dir"`, `Got 'it\'s a "c:\\dir"'`, "Got '[query]'"},
		{"ASCII JSON", "caf\u00e9 \U0001f600", `Got "caf\u00e9 \ud83d\ude00"`, `Got "[query]"`},
		{"regexp characters", `a.b*(c)[d]$1`, `Got a.b*(c)[d]$1, axb`, "Got [query], axb"},
		{"blank query", " ", "Query is missing.", "Query is missing."},
		{"longer than the message", strings.Repeat("x", 5000), "Query is too long.", "Query is too long."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, body := range []string{
				`{"detail":{"error":` + asJSON(c.message) + `}}`,
				`{"detail":[{"loc":["body","query"],"type":"value_error","input":` + asJSON(c.query) + `,"msg":` + asJSON(c.message) + `}]}`,
			} {
				want := c.want
				if strings.HasPrefix(body, `{"detail":[`) {
					want = "query: " + want
				}
				tavilyServer(t, 400, nil, body)
				if _, pe := tavilySearch(t, &SearchRequest{Query: c.query}); pe == nil || pe.Message != want {
					t.Errorf("got %+v, want message %q", pe, want)
				}
			}
		})
	}
}

func TestTavilyErrorHidesDomains(t *testing.T) {
	many := make([]string, 200)
	for i := range many {
		many[i] = strings.Repeat("a", 250) + fmt.Sprint(i)
	}
	cases := []struct {
		name, query   string
		domains       []string
		message, want string
	}{
		{"included and excluded", "city news", []string{"a.example", "-b.example"}, `Bad domains: "A.example", b.example (city news)`, `Bad domains: "[domain]", [domain] ([query])`},
		{"longest first", "metro", []string{"x.example", "news.x.example", "metro.example"}, "news.x.example x.example metro.example metro", "[domain] [domain] [domain] [query]"},
		{"placeholders are not searched", "query", []string{"domain", "o", "q"}, "query domain o", "[query] [domain] [domain]"},
		{"not in the message", "metro", many, "Invalid query.", "Invalid query."},
		{"too costly to search", "metro", many, strings.Repeat("a", 60000), "[domain]"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tavilyServer(t, 400, nil, `{"detail":{"error":`+fmt.Sprintf("%q", c.message)+`}}`)
			_, pe := tavilySearch(t, &SearchRequest{Query: c.query, DomainFilter: c.domains})
			if pe == nil || pe.Message != c.want {
				t.Errorf("got %+v, want message %q", pe, c.want)
			}
		})
	}
}

// The query is replaced before the message is cut, so no part of it survives
// at the cut.
func TestTavilyErrorTruncatedAfterRedaction(t *testing.T) {
	pad := strings.Repeat(".", maxMessageLen-8)
	tavilyServer(t, 400, nil, `{"detail":{"error":"`+pad+tavilySentinel+`"}}`)
	_, pe := tavilySearch(t, &SearchRequest{Query: tavilySentinel})
	if pe == nil || pe.Message != pad+"[query]" {
		t.Fatalf("got %+v", pe)
	}

	// A very long query that may be in the message: the whole message goes.
	long := strings.Repeat("x", 2*maxMessageLen)
	tavilyServer(t, 400, nil, `{"detail":{"error":"Bad query: `+long+`"}}`)
	_, pe = tavilySearch(t, &SearchRequest{Query: long})
	if pe == nil || pe.Message != "[query]" {
		t.Fatalf("got %+v", pe)
	}

	// A body over the read limit is cut mid-JSON: nothing of it is reported.
	tavilyServer(t, 400, nil, `{"detail":{"error":"`+strings.Repeat(".", MaxErrorBodyBytes-30)+tavilySentinel+`"}}`)
	_, pe = tavilySearch(t, &SearchRequest{Query: tavilySentinel})
	if pe == nil || pe.Message != "Bad Request" {
		t.Fatalf("got %+v", pe)
	}
}

func TestTavilyLogsNoContent(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)
	tavilyServer(t, 200, nil, tavilyFixture(t, "search_response.json"))
	if _, pe := tavilySearch(t, &SearchRequest{Query: tavilySentinel, IncludeRawContent: true}); pe != nil {
		t.Fatal(pe)
	}
	for _, s := range []string{tavilySentinel, "example.com", "Snippet", "Page A", "HTTP date"} {
		if strings.Contains(buf.String(), s) {
			t.Errorf("log contains %q: %s", s, buf.String())
		}
	}
}

func TestTavilyCancelAndTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer partial" {
			fmt.Fprint(w, `{"results":[`)
			w.(http.Flusher).Flush()
		}
		<-release
	}))
	defer srv.Close()
	defer close(release)
	t.Setenv("TAVILY_BASE_URL", srv.URL)
	for _, key := range []string{"silent", "partial"} {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(50*time.Millisecond, cancel)
		if _, err := (&TavilyProvider{}).Search(ctx, &SearchRequest{Query: "q"}, key); err != context.Canceled {
			t.Errorf("%s: want context.Canceled, got %v", key, err)
		}
		ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
		_, err := (&TavilyProvider{}).Search(ctx, &SearchRequest{Query: "q"}, key)
		cancel()
		var pe *ProviderError
		if !errors.As(err, &pe) || pe.Class != ErrorClassTransient {
			t.Errorf("%s: want transient on timeout, got %v", key, err)
		}
	}
}

func TestTavilyListModelsAndHealthCheck(t *testing.T) {
	var calls atomic.Int32
	status, body := 200, tavilyFixture(t, "usage.json")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/usage" || r.Header.Get("Authorization") != "Bearer tvly-k" {
			t.Errorf("%s %s %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	defer srv.Close()
	t.Setenv("TAVILY_BASE_URL", srv.URL)
	p := &TavilyProvider{}

	models, err := p.ListModels(context.Background(), "tvly-k")
	if err != nil || models == nil || len(models) != 0 || calls.Load() != 1 {
		t.Fatalf("ListModels = %v, %v (%d calls)", models, err, calls.Load())
	}
	hr, err := p.HealthCheck(context.Background(), "tvly-k")
	if err != nil || !hr.OK || calls.Load() != 2 {
		t.Fatalf("HealthCheck = %+v, %v (%d calls)", hr, err, calls.Load())
	}

	status, body = 401, `{"detail":{"error":"Unauthorized: missing or invalid API key."}}`
	_, err = p.ListModels(context.Background(), "tvly-k")
	var pe *ProviderError
	if !errors.As(err, &pe) || pe.Class != ErrorClassAuth {
		t.Fatalf("want auth ProviderError, got %v", err)
	}
	hr, err = p.HealthCheck(context.Background(), "tvly-k")
	if err != nil || hr.OK || hr.Error != "auth" {
		t.Fatalf("HealthCheck = %+v, %v", hr, err)
	}
}

func TestTavilyRefusesChat(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer srv.Close()
	t.Setenv("TAVILY_BASE_URL", srv.URL)
	p := &TavilyProvider{}
	_, cerr := p.Complete(context.Background(), &ChatRequest{Model: "m"}, "k")
	_, serr := p.Stream(context.Background(), &ChatRequest{Model: "m"}, "k")
	for _, err := range []error{cerr, serr} {
		var pe *ProviderError
		if !errors.As(err, &pe) || pe.Class != ErrorClassBadRequest || pe.Code != "chat_not_supported" {
			t.Errorf("got %v", err)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("%d network calls", calls.Load())
	}
}
