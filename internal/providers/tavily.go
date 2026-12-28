package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// TavilyProvider is the Tavily web search adapter. It serves no models.
type TavilyProvider struct{}

func init() { Register(&TavilyProvider{}) }

func (t *TavilyProvider) Name() string { return "tavily" }

func (t *TavilyProvider) DefaultModels() []string { return nil }

func (t *TavilyProvider) SearchModel() string { return "search-basic" }

// SearchOnly marks the provider as serving no models.
func (t *TavilyProvider) SearchOnly() {}

func (t *TavilyProvider) baseURL() string {
	return strings.TrimRight(envOrDef("TAVILY_BASE_URL", "https://api.tavily.com"), "/")
}

// maxTavilyExcludes is Tavily's limit on exclude_domains.
const maxTavilyExcludes = 150

// tavilySearchReq is the body of POST /search. The depth is always sent, so a
// search costs one credit.
type tavilySearchReq struct {
	Query                string   `json:"query"`
	MaxResults           int      `json:"max_results"`
	SearchDepth          string   `json:"search_depth"`
	IncludePublishedDate bool     `json:"include_published_date"`
	IncludeUsage         bool     `json:"include_usage"`
	IncludeRawContent    string   `json:"include_raw_content,omitempty"`
	Country              string   `json:"country,omitempty"`
	StartDate            string   `json:"start_date,omitempty"`
	EndDate              string   `json:"end_date,omitempty"`
	TimeRange            string   `json:"time_range,omitempty"`
	IncludeDomains       []string `json:"include_domains,omitempty"`
	ExcludeDomains       []string `json:"exclude_domains,omitempty"`
}

type tavilySearchResp struct {
	Results []struct {
		URL           string  `json:"url"`
		Title         string  `json:"title"`
		Content       *string `json:"content"`
		RawContent    *string `json:"raw_content"`
		PublishedDate any     `json:"published_date"`
	} `json:"results"`
	Usage struct {
		Credits *float64 `json:"credits"`
	} `json:"usage"`
}

func (t *TavilyProvider) Search(ctx context.Context, req *SearchRequest, apiKey string) (*SearchResponse, error) {
	wire := tavilySearchReq{
		Query:                req.Query,
		MaxResults:           req.MaxResults,
		SearchDepth:          "basic",
		IncludePublishedDate: true,
		IncludeUsage:         true,
		Country:              tavilyCountries[req.Country],
		StartDate:            req.AfterDate,
		EndDate:              req.BeforeDate,
		TimeRange:            req.Recency,
	}
	if req.Country != "" && wire.Country == "" {
		return nil, &ProviderError{Class: ErrorClassBadRequest, Message: "Tavily has no name for the country code " + req.Country}
	}
	for _, d := range req.DomainFilter {
		if x, excluded := strings.CutPrefix(d, "-"); excluded {
			wire.ExcludeDomains = append(wire.ExcludeDomains, x)
		} else {
			wire.IncludeDomains = append(wire.IncludeDomains, d)
		}
	}
	if len(wire.ExcludeDomains) > maxTavilyExcludes {
		return nil, &ProviderError{Class: ErrorClassBadRequest, Message: fmt.Sprintf("Tavily takes at most %d excluded domains", maxTavilyExcludes)}
	}
	if req.IncludeRawContent {
		wire.IncludeRawContent = "markdown"
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, t.baseURL()+"/search", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := doRequest(ctx, httpReq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, failureFromResponse(resp, tavilyClassifier{query: req.Query, domains: append(wire.IncludeDomains, wire.ExcludeDomains...)})
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	if err != nil {
		if pe, cancelled := TransportError(ctx, err); !cancelled {
			return nil, pe
		}
		return nil, context.Canceled
	}
	observeResponseFields(httpReq.URL.Host, "search", raw) // field names only
	var r tavilySearchResp
	if err := json.Unmarshal(raw, &r); err != nil || r.Results == nil {
		return nil, &ProviderError{Class: ErrorClassTransient, HTTP: resp.StatusCode, Code: "invalid_response", Message: "provider returned an unparseable search response"}
	}
	out := &SearchResponse{Results: make([]SearchResult, 0, len(r.Results)), Credits: r.Usage.Credits}
	for _, x := range r.Results {
		if x.URL == "" {
			continue
		}
		res := SearchResult{URL: x.URL, Title: x.Title, Snippet: x.Content, Date: parsePublishedDate(x.PublishedDate)}
		if req.IncludeRawContent {
			res.RawContent = x.RawContent
		}
		out.Results = append(out.Results, res)
	}
	return out, nil
}

// parsePublishedDate reads an HTTP date, RFC 3339 or YYYY-MM-DD as UTC;
// anything else is nil (unknown).
func parsePublishedDate(v any) *time.Time {
	s, _ := v.(string)
	for _, layout := range []string{http.TimeFormat, time.RFC3339, time.DateOnly} {
		if d, err := time.Parse(layout, s); err == nil {
			d = d.UTC()
			return &d
		}
	}
	return nil
}

// ListModels checks the key with GET /usage, which costs no credits (Tavily
// allows 10 calls per 10 minutes). There are no models to list.
func (t *TavilyProvider) ListModels(ctx context.Context, apiKey string) ([]ModelInfo, error) {
	if _, err := doGetJSON(ctx, t.baseURL()+"/usage", bearer(apiKey, nil), t); err != nil {
		return nil, err
	}
	return []ModelInfo{}, nil
}

func (t *TavilyProvider) HealthCheck(ctx context.Context, apiKey string) (*HealthResult, error) {
	start := time.Now()
	_, err := t.ListModels(ctx, apiKey)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		if pe, ok := err.(*ProviderError); ok {
			return &HealthResult{OK: false, LatencyMs: latency, Error: string(pe.Class)}, nil
		}
		return &HealthResult{OK: false, LatencyMs: latency, Error: "request_failed"}, nil
	}
	return &HealthResult{OK: true, LatencyMs: latency}, nil
}

func (t *TavilyProvider) Complete(context.Context, *ChatRequest, string) (*ChatResponse, error) {
	return nil, errTavilyChat()
}

func (t *TavilyProvider) Stream(context.Context, *ChatRequest, string) (<-chan ChatChunk, error) {
	return nil, errTavilyChat()
}

func errTavilyChat() *ProviderError {
	return &ProviderError{Class: ErrorClassBadRequest, Code: "chat_not_supported", Message: "Tavily serves web search only"}
}

// Classify applies Tavily's rules (error-classification.md).
func (t *TavilyProvider) Classify(status int, h http.Header, body []byte) *ProviderError {
	return tavilyClassifier{}.Classify(status, h, body)
}

// tavilyClassifier classifies the failure of a search for query on domains,
// which are replaced in the message before the message is cut to length.
type tavilyClassifier struct {
	query   string
	domains []string
}

func (c tavilyClassifier) Classify(status int, h http.Header, body []byte) *ProviderError {
	// Tavily's body has its own shape: the generic rules see only the status.
	pe := Classify(status, h, nil)
	switch status {
	case 432, 433: // key or plan limit, pay-as-you-go limit
		pe.Class = ErrorClassInsufficientCredit
		pe.Code = fmt.Sprintf("tavily_%d", status)
	case 434: // flex-tier capacity
		pe.Class = ErrorClassTransient
		pe.Code = "tavily_434"
	case http.StatusNotFound: // not a missing model here
		pe.Class = ErrorClassTransient
	}
	code, msg := parseTavilyError(body)
	if status == http.StatusUnprocessableEntity {
		pe.Code = truncate(code, maxCodeLen)
	}
	if msg != "" {
		pe.Message = truncate(redactRequest(msg, c.query, c.domains), maxMessageLen)
	}
	return pe
}

// parseTavilyError reads {"detail":{"error":"…"}} or the first item of a 422's
// {"detail":[{"loc":[…],"msg":"…","type":"…"}]}. The item's "input" echoes the
// caller's value and is deliberately not decoded.
func parseTavilyError(body []byte) (code, msg string) {
	var top struct {
		Detail json.RawMessage `json:"detail"`
	}
	if json.Unmarshal(body, &top) != nil {
		return "", ""
	}
	var obj struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(top.Detail, &obj) == nil {
		return "", obj.Error
	}
	var items []struct {
		Loc  []any  `json:"loc"`
		Msg  string `json:"msg"`
		Type string `json:"type"`
	}
	if json.Unmarshal(top.Detail, &items) != nil || len(items) == 0 {
		return "", ""
	}
	it := items[0]
	var loc []string
	for i, l := range it.Loc {
		if i == 0 && l == "body" {
			continue
		}
		loc = append(loc, fmt.Sprint(l))
	}
	if len(loc) == 0 {
		return it.Type, it.Msg
	}
	return it.Type, strings.Join(loc, ".") + ": " + it.Msg
}

// maxRedactWork bounds the cost of matching (runes searched for x message bytes).
const maxRedactWork = 5_000_000

// redactRequest replaces every occurrence of query in msg with "[query]" and of
// a domain with "[domain]". The longest text wins, so that no part of it is left.
func redactRequest(msg, query string, domains []string) string {
	var found []string // texts that may occur in msg
	var isQuery *regexp.Regexp
	work := 0
	for i, s := range append([]string{query}, domains...) {
		// Every rune takes at least one byte of msg, so a longer text cannot occur.
		n := utf8.RuneCountInString(strings.Join(strings.Fields(s), ""))
		if n == 0 || n > len(msg) {
			continue
		}
		// Costly to match, and little of the message would be left.
		if work += n * len(msg); n > maxMessageLen || work > maxRedactWork {
			if i == 0 {
				return "[query]"
			}
			return "[domain]"
		}
		found = append(found, s)
		if i == 0 {
			isQuery = regexp.MustCompile(`(?i)^(?:` + textPattern(query) + `)$`)
		}
	}
	if len(found) == 0 {
		return msg
	}
	sort.SliceStable(found, func(i, j int) bool { return len(found[i]) > len(found[j]) })
	for i, s := range found {
		found[i] = textPattern(s)
	}
	return regexp.MustCompile(`(?i)`+strings.Join(found, "|")).ReplaceAllStringFunc(msg, func(m string) string {
		if isQuery != nil && isQuery.MatchString(m) {
			return "[query]"
		}
		return "[domain]"
	})
}

// textPattern matches text whatever its white space, and also when it is
// escaped as in JSON or a quoted Python string.
func textPattern(text string) string {
	var re strings.Builder
	for i, w := range strings.Fields(text) {
		if i > 0 {
			re.WriteString(`(?:[\s\p{Z}\x{85}]|\\+(?:[nrtvf]|u[0-9a-f]{4}|x[0-9a-f]{2}))+`)
		}
		for _, r := range w {
			if r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
				re.WriteRune(r)
				continue
			}
			re.WriteString(`(?:\\*` + regexp.QuoteMeta(string(r)) + `|`)
			for _, u := range utf16.Encode([]rune{r}) {
				fmt.Fprintf(&re, `\\+u%04x`, u)
			}
			re.WriteString(`)`)
		}
	}
	return re.String()
}
