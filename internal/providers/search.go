package providers

import (
	"context"
	"time"
)

// SearchRequest is the unified web search request passed to adapters. The
// handler has validated it.
type SearchRequest struct {
	Query                 string
	MaxResults            int
	Country               string   // upper-case ISO 3166-1 alpha-2 code or ""
	AfterDate, BeforeDate string   // YYYY-MM-DD or ""
	Recency               string   // "day" | "week" | "month" | "year" | ""
	DomainFilter          []string // as sent; a leading "-" excludes
	IncludeRawContent     bool
}

// SearchResult is one web result.
type SearchResult struct {
	URL, Title string
	Snippet    *string    // nil = the provider gives none
	Date       *time.Time // nil = unknown
	RawContent *string    // only with IncludeRawContent; nil = unavailable
}

// SearchResponse is a successful search, most relevant result first.
type SearchResponse struct {
	Results []SearchResult
	Credits *float64 // provider-reported credits; nil = not reported
	Usage   Usage    // token usage, for providers that bill tokens
}

// Searcher is implemented by adapters that serve web search. Providers without
// it are left out of /v1/search plans.
type Searcher interface {
	Search(ctx context.Context, req *SearchRequest, apiKey string) (*SearchResponse, error)
	// SearchModel is logged as the provider model id and used as the
	// rate-limit scope.
	SearchModel() string
}

// SearchOnly marks a provider that serves no models.
type SearchOnly interface{ SearchOnly() }

// SupportsSearch reports whether the provider (id or alias) has a search
// adapter.
func SupportsSearch(name string) bool {
	p, err := Get(name)
	if err != nil {
		return false
	}
	_, ok := p.(Searcher)
	return ok
}

// ServesModels reports whether the provider (id or alias) has a model catalog:
// false only for registered search-only providers. An unknown name is true, so
// that callers handle it as they always did.
func ServesModels(name string) bool {
	p, err := Get(name)
	if err != nil {
		return true
	}
	_, ok := p.(SearchOnly)
	return !ok
}
