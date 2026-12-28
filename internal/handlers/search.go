package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/zer0-router/zer0/internal/auth"
	"github.com/zer0-router/zer0/internal/catalog"
	"github.com/zer0-router/zer0/internal/pricing"
	"github.com/zer0-router/zer0/internal/providers"
	"github.com/zer0-router/zer0/internal/routing"
	"github.com/zer0-router/zer0/internal/tokens"
)

const (
	searchCanonical = "web-search" // canonical name in headers, messages, allowlists and the request log
	searchKind      = "search"     // request kind; not a catalog kind

	searchAttemptTimeout = 30 * time.Second
	defaultSearchResults = 10
	maxSearchResults     = 20
	maxSearchDomains     = 200
	maxSearchDomainLen   = 253
)

// searchProviders is the fixed provider order for search. The org's priority
// list is about chat and is not used; providers without a Searcher are left out.
var searchProviders = []string{"tavily", "anthropic"}

// unsupportedSearchFields are the fields of the common search API format that
// router0 refuses, so that nothing the caller asks for is dropped silently.
var unsupportedSearchFields = []string{"max_tokens_per_page", "search_type", "search_language_filter", "latitude", "longitude",
	"snapshot_as_of", "last_updated_after_filter", "last_updated_before_filter", "display_server_time"}

var (
	searchRecencies = []string{"day", "week", "month", "year"}
	alpha2Code      = regexp.MustCompile(`^[A-Za-z]{2}$`)
)

// parseSearch validates the request body. Fields are decoded one by one so a
// wrong JSON type is reported for its field; null means not given. Messages
// never repeat the caller's values.
func parseSearch(raw []byte) (*providers.SearchRequest, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	for _, name := range unsupportedSearchFields {
		if v, ok := fields[name]; ok && string(v) != "null" {
			return nil, &paramError{name, fmt.Sprintf("'%s' is not supported", name)}
		}
	}
	const (
		countryWant = "a two-letter ISO 3166-1 country code"
		dateWant    = "a date (MM/DD/YYYY)"
		recencyWant = `"day", "week", "month" or "year"; no provider here supports "hour"`
	)
	mustBe := func(name, want string) error {
		return &paramError{name, fmt.Sprintf("'%s' must be %s", name, want)}
	}
	resultsWant := fmt.Sprintf("an integer from 1 to %d", maxSearchResults)
	req := &providers.SearchRequest{MaxResults: defaultSearchResults}
	var country, after, before, recency *string
	for _, f := range []struct {
		name, want string
		dst        any
	}{
		{"query", "a single string: send one query per request", &req.Query},
		{"max_results", resultsWant, &req.MaxResults},
		{"country", countryWant, &country},
		{"search_domain_filter", "an array of strings", &req.DomainFilter},
		{"search_after_date_filter", dateWant, &after},
		{"search_before_date_filter", dateWant, &before},
		{"search_recency_filter", recencyWant, &recency},
		{"include_raw_content", "a boolean", &req.IncludeRawContent},
	} {
		if v, ok := fields[f.name]; ok && json.Unmarshal(v, f.dst) != nil {
			return nil, mustBe(f.name, f.want)
		}
	}

	req.Query = strings.TrimSpace(req.Query)
	if req.Query == "" {
		return nil, &paramError{"query", "The 'query' field is required and must not be empty"}
	}
	if req.MaxResults < 1 || req.MaxResults > maxSearchResults {
		return nil, mustBe("max_results", resultsWant)
	}
	if country != nil {
		if !alpha2Code.MatchString(*country) {
			return nil, mustBe("country", countryWant)
		}
		req.Country = strings.ToUpper(*country)
	}
	if n := len(req.DomainFilter); n > maxSearchDomains {
		return nil, &paramError{"search_domain_filter", fmt.Sprintf("'search_domain_filter' has %d items; at most %d per request", n, maxSearchDomains)}
	}
	for i, d := range req.DomainFilter {
		if d == "" || d == "-" || utf8.RuneCountInString(d) > maxSearchDomainLen {
			return nil, &paramError{"search_domain_filter", fmt.Sprintf(
				`'search_domain_filter[%d]' must be a domain of 1 to %d characters, with a leading "-" to exclude it`, i, maxSearchDomainLen)}
		}
	}
	for _, d := range []struct {
		name string
		in   *string
		out  *string
	}{{"search_after_date_filter", after, &req.AfterDate}, {"search_before_date_filter", before, &req.BeforeDate}} {
		if d.in == nil {
			continue
		}
		day, err := time.Parse("01/02/2006", *d.in)
		if err != nil {
			return nil, mustBe(d.name, dateWant)
		}
		*d.out = day.Format(time.DateOnly)
	}
	if after != nil && before != nil && req.BeforeDate < req.AfterDate { // YYYY-MM-DD sorts by date
		return nil, &paramError{"search_before_date_filter", "'search_before_date_filter' must not be before 'search_after_date_filter'"}
	}
	if recency != nil {
		if !slices.Contains(searchRecencies, *recency) {
			return nil, mustBe("search_recency_filter", recencyWant)
		}
		if after != nil || before != nil {
			return nil, &paramError{"search_recency_filter", "'search_recency_filter' cannot be combined with a date filter"}
		}
		req.Recency = *recency
	}
	return req, nil
}

// Search handles POST /v1/search: web search in the common search API format
// (Perplexity's; raw_content is router0's only addition), routed like
// embeddings (failover, cooldowns, budgets, allowlists, request log and
// X-Router0-* headers) but without the model catalog, aliases or the org's
// provider priority. The query and the results are never logged.
func (h *InferenceHandler) Search(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rs := &reqState{id: "r0-" + strings.ReplaceAll(uuid.NewString(), "-", ""), start: time.Now(), aliasStep: -1,
		kind: searchKind, requested: searchCanonical, canonical: searchCanonical}
	w.Header().Set("X-Router0-Request-Id", rs.id)

	p, ok := auth.PrincipalFromCtx(ctx)
	if !ok {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "Missing or invalid router0 token", "", nil)
		return
	}
	rs.orgID, rs.tokenID, rs.tokenName = p.OrgID, p.TokenID, p.TokenName

	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large",
			fmt.Sprintf("Request body exceeds %d MiB", maxRequestBody>>20), "", nil)
		return
	}
	var base *providers.SearchRequest
	if err == nil {
		base, err = parseSearch(raw)
	}
	if err != nil {
		var pe *paramError
		if errors.As(err, &pe) {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_parameter", pe.msg, pe.param, nil)
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Request body is not valid JSON", "", nil)
		return
	}

	override, unknown := routing.ParseProviderOverride(r.Header.Get(providersHeader))
	if unknown != "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_provider_override",
			fmt.Sprintf("Unknown provider %q in %s", unknown, providersHeader), "", nil)
		return
	}

	var policy tokens.Policy
	if h.budgets != nil {
		policy = h.budgets.Policy(ctx, rs.tokenID)
		if b := policy.Budget; b.Exceeded() {
			h.failEarly(w, rs, http.StatusPaymentRequired, "insufficient_credits", "token_budget_exceeded",
				fmt.Sprintf("This service token reached its monthly budget of $%.4f (estimated spend $%.6f this month). "+
					"It resets at 00:00 UTC on the 1st, or an org owner/admin can raise it on the Tokens page.", b.BudgetUSD, b.SpendUSD), "")
			return
		}
	}
	if !policy.Allows(searchCanonical, searchCanonical) {
		h.failEarly(w, rs, http.StatusForbidden, "invalid_request_error", "model_not_allowed",
			`This service token may not use web search. An org owner/admin can add "web-search" to its allowed models on the Tokens page.`, "")
		return
	}

	plan, secret, ok := h.searchPlan(ctx, w, rs, override)
	if !ok {
		return
	}
	h.serveSearch(w, r, rs, base, plan, secret)
}

// searchPlan builds the candidate plan from the org's active keys on search
// providers. On failure it has written the error response and returns ok=false.
func (h *InferenceHandler) searchPlan(ctx context.Context, w http.ResponseWriter, rs *reqState, override []string) ([]routing.Candidate, secretFunc, bool) {
	var entries []catalog.Entry
	for _, name := range searchProviders {
		prov, _ := providers.Get(name)
		if s, ok := prov.(providers.Searcher); ok {
			entries = append(entries, catalog.Entry{Canonical: searchCanonical, Provider: name, ProviderModelID: s.SearchModel()})
		}
	}
	keysBy, keyByID, err := h.loadKeys(ctx, rs, slices.Clone(searchProviders)) // loadKeys sorts its argument
	if err != nil {
		h.failEarly(w, rs, http.StatusServiceUnavailable, "upstream_error", "router_unavailable", "Routing is temporarily unavailable", "")
		return nil, nil, false
	}
	plan := routing.BuildPlan(entries, searchProviders, override, keysBy)
	if len(plan) == 0 {
		msg := "Web search is not set up for this organization: an org owner/admin can add a Tavily key on the Provider Keys page."
		if len(override) > 0 {
			msg = fmt.Sprintf("No provider in %s (%s) has an active web search key in this organization.", providersHeader, strings.Join(override, ","))
		}
		h.failEarly(w, rs, http.StatusNotFound, "invalid_request_error", "search_not_configured", msg, "")
		return nil, nil, false
	}
	return plan, h.secretFor(keyByID), true
}

func (h *InferenceHandler) serveSearch(w http.ResponseWriter, r *http.Request, rs *reqState, base *providers.SearchRequest,
	plan []routing.Candidate, secret secretFunc) {
	ex := h.exec.WithAttemptTimeout(searchAttemptTimeout).ForRequest(rs.orgID, rs.requested, secret)
	var resp *providers.SearchResponse
	res := ex.Run(r.Context(), plan, func(ctx context.Context, c routing.Candidate, apiKey string) error {
		prov, _ := providers.Get(c.Provider)
		s, ok := prov.(providers.Searcher)
		if !ok {
			return unknownProvider(c.Provider)
		}
		req := *base
		out, err := s.Search(ctx, &req, apiKey)
		if err != nil {
			// A search has no model: never answer model_not_found or touch the catalog.
			var pe *providers.ProviderError
			if errors.As(err, &pe) && pe.Class == providers.ErrorClassModelUnavailable {
				t := *pe
				t.Class = providers.ErrorClassTransient
				return &t
			}
			return err
		}
		resp = out
		return nil
	})
	if res.Winner == nil || resp == nil {
		h.failFinal(w, rs, res)
		return
	}
	h.setBaseHeaders(w, rs, len(res.Attempts))
	setWinnerHeaders(w, res.Winner, time.Since(rs.start))

	results := make([]map[string]any, len(resp.Results))
	for i, sr := range resp.Results {
		m := map[string]any{"url": sr.URL, "title": sr.Title, "snippet": sr.Snippet, "date": nil}
		if sr.Date != nil {
			m["date"] = sr.Date.UTC().Format(time.DateOnly)
		}
		if base.IncludeRawContent {
			m["raw_content"] = sr.RawContent
		}
		results[i] = m
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "search", "id": rs.id, "results": results})
	est := pricing.Search(res.Winner.Provider, resp.Credits)
	h.finish(rs, outcome{
		provider: res.Winner.Provider, providerModel: res.Winner.ProviderModelID, keyID: res.Winner.KeyID, keyLabel: res.Winner.KeyLabel,
		status: "success", httpStatus: http.StatusOK,
		cost: est.CostUSD, costSource: est.Source, attempts: res.Attempts,
	})
}
