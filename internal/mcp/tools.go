package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/zer0-router/zer0/internal/analytics"
)

// Store is the read-only data the tools need. Every method is scoped to orgID.
type Store interface {
	// Models returns the servable chat and embedding models (canonical name -> providers) matching q, plus aliases.
	Models(ctx context.Context, orgID, q string) ([]ModelInfo, error)
	// Keys returns each provider key's non-secret state (never key material).
	Keys(ctx context.Context, orgID string) ([]KeyInfo, error)
	// Usage aggregates request_metadata in [from, to) grouped by "model", "token" or "provider".
	Usage(ctx context.Context, orgID string, from, to time.Time, groupBy string, f UsageFilter, limit int) (UsageResult, error)
	// UsageSeries aggregates request_metadata in [from, to) into UTC "hour" or "day" buckets (only non-empty ones).
	UsageSeries(ctx context.Context, orgID string, from, to time.Time, bucket string, f UsageFilter) ([]UsageBucket, error)
	// Reliability summarises errors, failovers and latency in [from, to) from the request log.
	Reliability(ctx context.Context, orgID string, from, to time.Time, f UsageFilter, limit int) (ReliabilityResult, error)
	// Latency returns latency and time-to-first-token percentiles per group in [from, to).
	Latency(ctx context.Context, orgID string, from, to time.Time, groupBy string, f UsageFilter, limit int) ([]analytics.Stats, bool, error)
	// MatchedTokens lists the service-token names a token filter matches.
	MatchedTokens(ctx context.Context, orgID, name string) ([]string, error)
	// TokenIDs maps service-token names to a token id (for links to the token's page).
	TokenIDs(ctx context.Context, orgID string) (map[string]string, error)
	// KeyBurn returns, per provider key id, the estimated cost of successful requests in [from, to).
	KeyBurn(ctx context.Context, orgID string, from, to time.Time) (map[string]KeyBurn, error)
}

// UsageFilter narrows usage queries; empty fields do not filter.
type UsageFilter struct {
	Token    string // service-token name: exact, or every token named "<Token>-…"
	Model    string // canonical model
	Provider string
	Alias    string // requested alias
	Kind     string // request kind: chat | embedding | search
}

type UsageBucket struct {
	Start time.Time
	UsageRow
}

// KeyBurn is one key's recent estimated spend.
type KeyBurn struct {
	CostUSD float64
	First   time.Time // first counted request in the window
}

// Latency holds percentiles in milliseconds.
type Latency struct {
	P50 int64 `json:"p50"`
	P90 int64 `json:"p90"`
	P95 int64 `json:"p95"`
	P99 int64 `json:"p99"`
}

type ReliabilitySummary struct {
	Requests            int64    `json:"requests"`
	Errors              int64    `json:"errors"`
	ErrorRate           float64  `json:"error_rate"`
	FailoverRequests    int64    `json:"failover_requests"`
	RecoveredByFailover int64    `json:"recovered_by_failover"`
	FailedAfterFailover int64    `json:"failed_after_failover"`
	SuccessLatencyMs    *Latency `json:"success_latency_ms"`
}

type FinalError struct {
	ErrorCode  string `json:"error_code"`
	HTTPStatus int    `json:"http_status,omitempty"`
	Count      int64  `json:"count"`
}

type ProviderReliability struct {
	Provider         string   `json:"provider"`
	AttemptsOK       int64    `json:"attempts_ok"`
	AttemptsError    int64    `json:"attempts_error"`
	AttemptsSkipped  int64    `json:"attempts_skipped"`
	SuccessLatencyMs *Latency `json:"success_latency_ms"`
}

type AttemptFailure struct {
	Provider  string `json:"provider"`
	Outcome   string `json:"outcome"`    // error | skipped
	ErrorType string `json:"error_type"` // error class for errors, skip reason for skipped
	Count     int64  `json:"count"`
}

type ReliabilityResult struct {
	Summary     ReliabilitySummary
	FinalErrors []FinalError
	Providers   []ProviderReliability
	Failures    []AttemptFailure
	// Models: requests that ended in an error, per "model @ provider" (provider
	// "none" = no provider could serve it), most errors first.
	Models []ModelReliability
	// AttemptDetails: failed/skipped upstream attempts per provider, provider
	// model, error type, HTTP status and provider error code.
	AttemptDetails []analytics.Failure
	// Total counts every matching row per list (before the limit).
	Total     map[string]int
	Truncated bool
}

// ModelReliability is one model-and-provider's failed requests.
type ModelReliability struct {
	Model     string  `json:"model"` // "<canonical model> @ <provider>"
	Requests  int64   `json:"requests"`
	Errors    int64   `json:"errors"`
	ErrorRate float64 `json:"error_rate"`
}

type ModelInfo struct {
	ID        string   `json:"id"`
	Kind      string   `json:"kind"` // chat (POST /v1/chat/completions) | embedding (POST /v1/embeddings)
	Providers []string `json:"providers"`
	AliasOf   string   `json:"alias_of,omitempty"`
	// Alias-only: how router0 routes it (strategy, capabilities, steps in order).
	Strategy     string          `json:"strategy,omitempty"`
	Capabilities []string        `json:"capabilities,omitempty"`
	Steps        []AliasStepInfo `json:"steps,omitempty"`
}

// AliasStepInfo is one alias step: Model on Provider ("any" = every provider in
// the org's order), Weight for the weighted strategy.
type AliasStepInfo struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Weight   int    `json:"weight"`
}

type KeyInfo struct {
	ID               string   `json:"-"` // internal join key, never returned
	Provider         string   `json:"provider"`
	Label            string   `json:"label"`
	Status           string   `json:"status"`
	MonthSpendUSD    float64  `json:"month_spend_usd"`
	MonthlyBudgetUSD *float64 `json:"monthly_budget_usd"`
	BalanceStatus    string   `json:"balance_status,omitempty"` // ok | exhausted | error; empty = never polled / unsupported
	RemainingUSD     *float64 `json:"remaining_usd"`
	LimitUSD         *float64 `json:"limit_usd"`
	BalancePolledAt  string   `json:"balance_polled_at,omitempty"`
}

type UsageRow struct {
	Key              string  `json:"key"`
	Requests         int64   `json:"requests"`
	Errors           int64   `json:"errors"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	EstimatedCostUSD float64 `json:"estimated_cost_usd"`
	// UnpricedRequests had tokens but no known price: their cost is missing from
	// estimated_cost_usd (not zero). Say so when it is not 0.
	UnpricedRequests int64 `json:"unpriced_requests"`
	// URL links to the group's own dashboard page (service tokens: the token's analytics page).
	URL string `json:"url,omitempty"`
}

type UsageResult struct {
	Rows      []UsageRow
	Totals    UsageRow // sums over every matching request
	Count     int      // groups that matched (before the limit)
	Truncated bool     // more groups existed than limit
}

type tool struct {
	Name        string
	Description string
	InputSchema map[string]any
	Run         func(ctx context.Context, orgID string, args json.RawMessage) (any, error)
	// Write marks an org-admin change: no readOnlyHint (Zer0 asks the person to
	// confirm first), needs the Zer0 role admin, audit-logged.
	Write bool
	// Destructive: the change removes access or cannot be undone from Zer0.
	Destructive bool
}

func obj(props map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": props, "additionalProperties": false}
}

func decode(args json.RawMessage, into any) error {
	if len(bytes.TrimSpace(args)) == 0 || string(bytes.TrimSpace(args)) == "null" {
		return nil
	}
	if err := json.Unmarshal(args, into); err != nil {
		return userError("invalid arguments: " + err.Error())
	}
	return nil
}

// failed logs the real error and returns a model-safe one.
func failed(name string, err error) error {
	slog.Error("mcp: tool failed", "tool", name, "error", err)
	return userError("router0 could not read this data right now; try again later")
}

// List limits (agent standard): `limit` defaults to 20 and is at most 50; every list
// result has `total` (all matches) and `truncated`. The model list is the documented
// exception (hundreds of models): default 50, at most 200.
const (
	defaultLimit   = 20
	maxLimit       = 50
	defaultModels  = 50
	maxModels      = 200
	maxSpanDays    = 92  // longest custom range
	maxHourlySpan  = 7   // days; hourly buckets only up to this span
	autoHourlySpan = 48  // hours; bucket=auto picks hourly up to this span
	maxFilterLen   = 200 // token/model/provider filter length
	burnWindowDays = 7   // run-out estimate looks at this many days of spend
)

// now is the clock (replaced in tests).
var now = func() time.Time { return time.Now().UTC() }

// Dashboard pages a result can link to (routes under dashboard/app/dashboard).
const (
	pageUsage     = "/dashboard/costs"
	pageTokens    = "/dashboard/tokens"
	pageProviders = "/dashboard/keys"
	pageModels    = "/dashboard/catalog"
	pageAliases   = "/dashboard/aliases"
	pageRouting   = "/dashboard/routing"
	pageRequests  = "/dashboard/requests"
	pageAnalytics = "/dashboard/analytics"
	pageAgent     = "/dashboard/analytics/agents/" // + service token id
)

// limitProp is the standard `limit` argument of a list tool.
func limitProp(what string) map[string]any {
	return map[string]any{"type": "integer", "minimum": 1, "maximum": maxLimit,
		"description": fmt.Sprintf("Max %s to return (default %d, at most %d). `total` says how many matched; `truncated` is true when more matched than were returned.", what, defaultLimit, maxLimit)}
}

// checkLimit applies the default and the bounds of a list tool's `limit`.
func checkLimit(n *int, def, max int) error {
	if *n == 0 {
		*n = def
	}
	if *n < 1 || *n > max {
		return userError(fmt.Sprintf("limit must be between 1 and %d", max))
	}
	return nil
}

// tokenLinks returns name -> link to the token's analytics page, nil without a public URL.
func tokenLinks(ctx context.Context, st Store, ln links, org string) map[string]string {
	if ln.base == "" {
		return nil
	}
	ids, err := st.TokenIDs(ctx, org)
	if err != nil {
		slog.Warn("mcp: token ids for links", "error", err)
		return nil
	}
	out := make(map[string]string, len(ids))
	for name, id := range ids {
		out[name] = ln.base + pageAgent + url.PathEscape(id)
	}
	return out
}

// links builds absolute dashboard URLs; the zero value yields none.
type links struct{ base string }

// newLinks accepts an absolute http(s) base URL; anything else disables links.
func newLinks(raw string) links {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return links{}
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		slog.Warn("mcp: ROUTER0_PUBLIC_URL is not an absolute http(s) URL; results will carry no dashboard links")
		return links{}
	}
	return links{base: raw}
}

// add sets out[key] to the absolute URL of page when a dashboard URL is configured.
func (l links) add(out map[string]any, key, page string) map[string]any {
	if l.base != "" {
		out[key] = l.base + page
	}
	return out
}

const linkNote = " The result includes `url`, a link to the matching router0 dashboard page; share it so people can look for themselves."

// windowArgs are the shared time-window arguments.
type windowArgs struct {
	Period string `json:"period"`
	From   string `json:"from"`
	To     string `json:"to"`
}

func windowProps(props map[string]any) map[string]any {
	props["period"] = map[string]any{
		"type": "string", "enum": []string{"today", "yesterday", "7d", "30d", "this_month", "last_month"},
		"description": "Named time window (UTC). 'today' and 'yesterday' are UTC calendar days; '7d' is the last 7×24 hours ('this week'). Default 30d (7d for get_reliability and get_latency). Do not combine with from/to.",
	}
	props["from"] = map[string]any{
		"type":        "string",
		"description": fmt.Sprintf("Custom range start (UTC): YYYY-MM-DD or RFC 3339, e.g. 2026-11-01 or 2026-11-01T09:00:00Z. Use instead of period. Max range %d days.", maxSpanDays),
	}
	props["to"] = map[string]any{
		"type":        "string",
		"description": "Custom range end (UTC), needs from. A plain date includes that whole day; an RFC 3339 time is exclusive. Default: now.",
	}
	return props
}

func parseTime(field, s string) (t time.Time, dateOnly bool, err error) {
	if t, e := time.Parse("2006-01-02", s); e == nil {
		return t, true, nil
	}
	if t, e := time.Parse(time.RFC3339, s); e == nil {
		return t.UTC(), false, nil
	}
	return time.Time{}, false, userError(field + " must be a date (YYYY-MM-DD) or an RFC 3339 time (2026-11-01T09:00:00Z)")
}

// resolveWindow turns period or from/to into [from, to) in UTC plus a label.
func resolveWindow(a windowArgs, now time.Time) (time.Time, time.Time, string, error) {
	a.From, a.To = strings.TrimSpace(a.From), strings.TrimSpace(a.To)
	if a.From == "" && a.To == "" {
		if a.Period == "" {
			a.Period = "30d"
		}
		from, to, err := period(a.Period, now)
		return from, to, a.Period, err
	}
	var zero time.Time
	if a.Period != "" {
		return zero, zero, "", userError("use either period or from/to, not both")
	}
	if a.From == "" {
		return zero, zero, "", userError("to needs from")
	}
	from, _, err := parseTime("from", a.From)
	if err != nil {
		return zero, zero, "", err
	}
	to := now
	if a.To != "" {
		t, dateOnly, err := parseTime("to", a.To)
		if err != nil {
			return zero, zero, "", err
		}
		if dateOnly {
			t = t.AddDate(0, 0, 1) // a plain date includes that day
		}
		if !from.Before(t) {
			return zero, zero, "", userError("from must be before to")
		}
		if t.Before(to) {
			to = t
		}
	}
	if !from.Before(to) {
		return zero, zero, "", userError("from must be in the past")
	}
	if to.Sub(from) > maxSpanDays*24*time.Hour {
		return zero, zero, "", userError(fmt.Sprintf("range too long: at most %d days between from and to", maxSpanDays))
	}
	return from, to, "custom", nil
}

type filterArgs struct {
	Token    string `json:"token"`
	Model    string `json:"model"`
	Provider string `json:"provider"`
	Alias    string `json:"alias"`
	Kind     string `json:"kind"`
}

func filterProps(props map[string]any) map[string]any {
	props["token"] = map[string]any{"type": "string", "description": "Only requests made with this service token (one per calling app/agent), by NAME: the exact name, or an app name that matches every token named '<name>-…' (e.g. 'sales0' matches 'sales0-2026-12'). The result lists `matched_tokens`."}
	props["model"] = map[string]any{"type": "string", "description": "Only this model, by exact canonical name as returned by list_models or group_by=model, e.g. 'gemini-4-argon'."}
	props["provider"] = map[string]any{"type": "string", "description": "Only this provider id: 'meshapi' (Mesh API), 'anthropic', 'google' (Gemini), 'openrouter', 'groq'."}
	props["alias"] = map[string]any{"type": "string", "description": "Only requests that asked for this model alias (see list_models)."}
	props["kind"] = map[string]any{"type": "string", "enum": []string{"chat", "embedding", "search"}, "description": "Only chat completions (/v1/chat/completions), only embeddings (/v1/embeddings) or only web search (/v1/search) requests."}
	return props
}

func (a filterArgs) filter() (UsageFilter, error) {
	f := UsageFilter{Token: strings.TrimSpace(a.Token), Model: strings.TrimSpace(a.Model), Provider: strings.TrimSpace(a.Provider), Alias: strings.TrimSpace(a.Alias), Kind: strings.TrimSpace(a.Kind)}
	if f.Kind != "" && f.Kind != "chat" && f.Kind != "embedding" && f.Kind != "search" {
		return UsageFilter{}, userError("kind must be chat, embedding or search")
	}
	if len(f.Token) > maxFilterLen || len(f.Model) > maxFilterLen || len(f.Provider) > maxFilterLen || len(f.Alias) > maxFilterLen {
		return UsageFilter{}, userError(fmt.Sprintf("token, model, provider and alias filters are at most %d characters", maxFilterLen))
	}
	switch strings.ToLower(f.Provider) {
	case "mesh", "mesh api", "mesh-api", "aifiesta":
		f.Provider = "meshapi"
	case "gemini":
		f.Provider = "google"
	}
	return f, nil
}

// matchedTokens adds `matched_tokens` to out when a token filter is set, so the
// caller can see which tokens "sales0" stood for (or that none matched).
func matchedTokens(ctx context.Context, st Store, org string, f UsageFilter, out map[string]any) {
	if f.Token == "" {
		return
	}
	if names, err := st.MatchedTokens(ctx, org, f.Token); err == nil {
		out["matched_tokens"] = names
	}
}

func (f UsageFilter) asMap() map[string]string {
	m := map[string]string{}
	if f.Token != "" {
		m["token"] = f.Token
	}
	if f.Model != "" {
		m["model"] = f.Model
	}
	if f.Provider != "" {
		m["provider"] = f.Provider
	}
	if f.Alias != "" {
		m["alias"] = f.Alias
	}
	if f.Kind != "" {
		m["kind"] = f.Kind
	}
	return m
}

// pickBucket resolves the bucket argument to "hour" or "day" for the span.
func pickBucket(arg string, span time.Duration) (string, error) {
	switch arg {
	case "", "auto":
		if span <= autoHourlySpan*time.Hour {
			return "hour", nil
		}
		return "day", nil
	case "day":
		return "day", nil
	case "hour":
		if span > maxHourlySpan*24*time.Hour {
			return "", userError(fmt.Sprintf("hourly buckets need a range of at most %d days; use bucket=day or a shorter range", maxHourlySpan))
		}
		return "hour", nil
	}
	return "", userError("bucket must be one of: auto, hour, day")
}

type seriesPoint struct {
	Start            string  `json:"start"`
	Requests         int64   `json:"requests"`
	Errors           int64   `json:"errors"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	EstimatedCostUSD float64 `json:"estimated_cost_usd"`
	UnpricedRequests int64   `json:"unpriced_requests"`
}

// fillSeries returns one point per bucket in [from, to), zero-filled, oldest first.
func fillSeries(got []UsageBucket, from, to time.Time, bucket string) []seriesPoint {
	step := 24 * time.Hour
	if bucket == "hour" {
		step = time.Hour
	}
	idx := make(map[int64]UsageRow, len(got))
	for _, b := range got {
		idx[b.Start.UTC().Truncate(step).Unix()] = b.UsageRow
	}
	out := []seriesPoint{}
	for t := from.UTC().Truncate(step); t.Before(to); t = t.Add(step) {
		r := idx[t.Unix()]
		out = append(out, seriesPoint{Start: t.Format(time.RFC3339), Requests: r.Requests, Errors: r.Errors,
			InputTokens: r.InputTokens, OutputTokens: r.OutputTokens, EstimatedCostUSD: r.EstimatedCostUSD, UnpricedRequests: r.UnpricedRequests})
	}
	return out
}

// Runout is a key's estimated credit run-out. Always an estimate.
type Runout struct {
	Estimate      bool    `json:"estimate"`
	BurnUSDPerDay float64 `json:"burn_usd_per_day"`
	BasisDays     float64 `json:"basis_days"`
	DaysLeft      float64 `json:"days_left"`
	RunoutDate    string  `json:"runout_date"`
}

const runoutMethod = "ESTIMATE, not a guarantee: burn_usd_per_day = router0's estimated cost of this key's successful requests over the last 7 days " +
	"divided by the days covered (basis_days; shorter for a key first used less than 7 days ago, minimum 1); days_left = remaining_usd at balance_polled_at / burn_usd_per_day, " +
	"counted from that poll. Assumes spend continues at the same rate and ignores top-ups and any spend outside router0. " +
	"runout_estimate is null when the provider reports no balance (only OpenRouter does) or the key had no spend in the last 7 days."

// estimateRunout is nil unless the key has a live positive-or-zero balance and recent spend.
func estimateRunout(k KeyInfo, b KeyBurn, at time.Time) *Runout {
	if k.RemainingUSD == nil || k.BalanceStatus == "error" || b.CostUSD <= 0 {
		return nil
	}
	days := float64(burnWindowDays)
	if !b.First.IsZero() {
		days = math.Min(days, math.Max(1, at.Sub(b.First).Hours()/24))
	}
	burn := b.CostUSD / days
	base := at
	if t, err := time.Parse(time.RFC3339, k.BalancePolledAt); err == nil {
		base = t
	}
	// cap at ten years: avoids duration overflow and false precision
	left := math.Min(3650, math.Max(0, *k.RemainingUSD)/burn)
	end := base.Add(time.Duration(left * 24 * float64(time.Hour)))
	daysLeft := math.Min(3650, math.Max(0, end.Sub(at).Hours()/24))
	return &Runout{Estimate: true, BurnUSDPerDay: round(burn, 6), BasisDays: round(days, 2),
		DaysLeft: round(daysLeft, 1), RunoutDate: end.UTC().Format("2006-01-02")}
}

func round(v float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.Round(v*p) / p
}

func buildTools(st Store, ln links) []tool {
	return []tool{
		{
			Name: "list_models",
			Description: "List the models router0 can currently serve for our org: chat models (kind 'chat', POST /v1/chat/completions) and embedding models (kind 'embedding', POST /v1/embeddings), " +
				"with canonical name, the providers behind it, and aliases with their kind, routing steps and strategy. Narrow with `kind`. " +
				"Use for 'which models do we have / can we use X through router0'. Use router0 for LLM gateway, model access, usage, spend and credits questions; " +
				"it knows nothing about documentation (use the docs agent) or other systems. Returns up to `limit` models (default 50, at most 200); `total` says how many matched and `truncated` whether more did; narrow with `query`." + linkNote + " (Catalog page.)",
			InputSchema: obj(map[string]any{
				"query": map[string]any{"type": "string", "description": "Case-insensitive substring of the model name, e.g. 'claude' or 'llama'."},
				"kind":  map[string]any{"type": "string", "enum": []string{"chat", "embedding"}, "description": "Only chat or only embedding models and aliases (default: both)."},
				"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": maxModels, "description": fmt.Sprintf("Max models to return (default %d, at most %d: there are hundreds of models).", defaultModels, maxModels)},
			}),
			Run: func(ctx context.Context, org string, raw json.RawMessage) (any, error) {
				var a struct {
					Query string `json:"query"`
					Kind  string `json:"kind"`
					Limit int    `json:"limit"`
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				if a.Kind != "" && a.Kind != "chat" && a.Kind != "embedding" {
					return nil, userError("kind must be chat or embedding")
				}
				if err := checkLimit(&a.Limit, defaultModels, maxModels); err != nil {
					return nil, err
				}
				ms, err := st.Models(ctx, org, strings.TrimSpace(a.Query))
				if err != nil {
					return nil, failed("list_models", err)
				}
				if a.Kind != "" {
					kept := ms[:0]
					for _, m := range ms {
						if m.Kind == a.Kind {
							kept = append(kept, m)
						}
					}
					ms = kept
				}
				sort.SliceStable(ms, func(i, j int) bool { return ms[i].ID < ms[j].ID })
				total := len(ms)
				if total > a.Limit {
					ms = ms[:a.Limit]
				}
				if ms == nil {
					ms = []ModelInfo{}
				}
				return ln.add(map[string]any{"models": ms, "total": total, "truncated": total > len(ms)}, "url", pageModels), nil
			},
		},
		{
			Name: "list_providers",
			Description: "List the LLM providers configured in router0 for our org with how many keys each has, key status (active/error), " +
				"and this month's estimated spend per provider. Never returns key values. Use for 'which providers do we use / is a provider key failing'. " +
				"For per-key remaining balance and run-out estimates use get_credits; for spend over a period use get_usage; for provider errors and latency use get_reliability." +
				linkNote + " (Provider Keys page.)",
			InputSchema: obj(map[string]any{"limit": limitProp("providers")}),
			Run: func(ctx context.Context, org string, raw json.RawMessage) (any, error) {
				var a struct {
					Limit int `json:"limit"`
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				if err := checkLimit(&a.Limit, defaultLimit, maxLimit); err != nil {
					return nil, err
				}
				ks, err := st.Keys(ctx, org)
				if err != nil {
					return nil, failed("list_providers", err)
				}
				type prov struct {
					Provider      string  `json:"provider"`
					Keys          int     `json:"keys"`
					ActiveKeys    int     `json:"active_keys"`
					MonthSpendUSD float64 `json:"month_spend_usd"`
				}
				idx := map[string]*prov{}
				var order []string
				for _, k := range ks {
					p := idx[k.Provider]
					if p == nil {
						p = &prov{Provider: k.Provider}
						idx[k.Provider] = p
						order = append(order, k.Provider)
					}
					p.Keys++
					if k.Status == "active" {
						p.ActiveKeys++
					}
					p.MonthSpendUSD += k.MonthSpendUSD
				}
				sort.Strings(order)
				total := len(order)
				if total > a.Limit {
					order = order[:a.Limit]
				}
				out := make([]prov, 0, len(order))
				for _, n := range order {
					out = append(out, *idx[n])
				}
				return ln.add(map[string]any{"providers": out, "month": now().Format("2006-01"), "total": total, "truncated": total > len(out)}, "url", pageProviders), nil
			},
		},
		{
			Name: "get_credits",
			Description: "Remaining credits/balance per provider key (label only, never key values), each key's monthly budget and month-to-date spend, " +
				"and `runout_estimate`: an ESTIMATE of when the key's credits run out (burn_usd_per_day, days_left, runout_date) from the last 7 days of spend; " +
				"always present it as an estimate and see `runout_method`. Only OpenRouter reports a live balance; other providers show no balance " +
				"(remaining_usd null, runout_estimate null) and only budget/spend. Use for 'how many credits are left / when do we run out / are we about to run out'. " +
				"Balances are polled periodically, see balance_polled_at for freshness." + linkNote + " (Provider Keys page.)",
			InputSchema: obj(map[string]any{"limit": limitProp("provider keys")}),
			Run: func(ctx context.Context, org string, raw json.RawMessage) (any, error) {
				var a struct {
					Limit int `json:"limit"`
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				if err := checkLimit(&a.Limit, defaultLimit, maxLimit); err != nil {
					return nil, err
				}
				ks, err := st.Keys(ctx, org)
				if err != nil {
					return nil, failed("get_credits", err)
				}
				at := now()
				burn, err := st.KeyBurn(ctx, org, at.AddDate(0, 0, -burnWindowDays), at)
				if err != nil {
					return nil, failed("get_credits", err)
				}
				total := len(ks)
				if total > a.Limit {
					ks = ks[:a.Limit]
				}
				type row struct {
					KeyInfo
					Runout *Runout `json:"runout_estimate"`
				}
				out := make([]row, 0, len(ks))
				for _, k := range ks {
					out = append(out, row{KeyInfo: k, Runout: estimateRunout(k, burn[k.ID], at)})
				}
				return ln.add(map[string]any{"keys": out, "total": total, "truncated": total > len(out), "runout_method": runoutMethod}, "url", pageProviders), nil
			},
		},
		{
			Name: "get_usage",
			Description: "Usage and estimated spend (USD) from router0's request log for a period, grouped by model, service token NAME (which app/agent called; never token values), provider, alias or kind (chat, embedding or web search requests). " +
				"Returns request/error counts, input/output tokens, estimated cost and `unpriced_requests` per group plus `totals` (all matching requests), top groups by cost (`limit`, default 20, at most 50; `total` = how many groups matched, `truncated` = more did). " +
				"Time window: a named `period` ('7d' = this week, 'yesterday', 'this_month', ...), or a custom `from`/`to` range (max 92 days). Narrow with `token`, `model`, `provider`, `alias` or `kind`; " +
				"e.g. 'what did sales0 spend this week?' = token='sales0', period='7d' (group_by=model shows it per model). " +
				"Use for 'how much did we spend on X', 'which model/app costs most', 'what did app Y spend last week', 'how many requests this week'. " +
				"For a per-day or per-hour trend use get_usage_timeseries. Costs are router0's estimates (provider-reported cost, else the provider's list price, else router0's price table), not provider invoices; " +
				"unpriced_requests had no known price, so their cost is missing, not zero: mention it when it is not 0." +
				linkNote + " (Costs page; with group_by=token also `tokens_url`, the Service tokens page, and each group's `url`, that token's analytics page.)",
			InputSchema: obj(filterProps(windowProps(map[string]any{
				"group_by": map[string]any{
					"type": "string", "enum": []string{"model", "token", "provider", "alias", "kind"},
					"description": "How to group rows. Default model. 'token' groups by service-token name (one per calling app); 'kind' splits chat, embedding and web search requests.",
				},
				"limit": limitProp("groups"),
			}))),
			Run: func(ctx context.Context, org string, raw json.RawMessage) (any, error) {
				var a struct {
					windowArgs
					filterArgs
					GroupBy string `json:"group_by"`
					Limit   int    `json:"limit"`
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				if a.GroupBy == "" {
					a.GroupBy = "model"
				}
				if err := checkLimit(&a.Limit, defaultLimit, maxLimit); err != nil {
					return nil, err
				}
				if a.GroupBy != "model" && a.GroupBy != "token" && a.GroupBy != "provider" && a.GroupBy != "alias" && a.GroupBy != "kind" {
					return nil, userError("group_by must be one of: model, token, provider, alias, kind")
				}
				f, err := a.filter()
				if err != nil {
					return nil, err
				}
				from, to, label, err := resolveWindow(a.windowArgs, now())
				if err != nil {
					return nil, err
				}
				res, err := st.Usage(ctx, org, from, to, a.GroupBy, f, a.Limit)
				if err != nil {
					return nil, failed("get_usage", err)
				}
				if res.Rows == nil {
					res.Rows = []UsageRow{}
				}
				if a.GroupBy == "token" {
					tl := tokenLinks(ctx, st, ln, org)
					for i := range res.Rows {
						res.Rows[i].URL = tl[res.Rows[i].Key]
					}
				}
				out := map[string]any{
					"period": label, "from": from.Format(time.RFC3339), "to": to.Format(time.RFC3339),
					"group_by": a.GroupBy, "filters": f.asMap(), "groups": res.Rows, "totals": res.Totals,
					"total": res.Count, "truncated": res.Truncated,
				}
				if a.GroupBy == "token" || f.Token != "" {
					ln.add(out, "tokens_url", pageTokens)
				}
				matchedTokens(ctx, st, org, f, out)
				return ln.add(out, "url", pageAnalytics), nil
			},
		},
		{
			Name: "get_usage_timeseries",
			Description: "Usage and estimated spend (USD) over time from router0's request log: one row per UTC day, or per hour for short ranges, oldest first, " +
				"each with request/error counts, input/output tokens and estimated cost, plus `totals`. Empty buckets are included as zeros (`total` = number of buckets; never truncated). " +
				"Time window: a named `period` or a custom `from`/`to` range (max 92 days). `bucket` is auto by default (hourly up to 48 hours, else daily); " +
				"hourly is allowed up to 7 days, so at most 169 hourly or 93 daily rows. Narrow with `token` (service-token/app name), `model`, `provider`, `alias` or `kind`. " +
				"Use for 'how did spend change day by day', 'when did the spike happen', 'requests per hour today', 'daily spend of app X this month'. " +
				"For a breakdown by model/app/provider use get_usage. Costs are router0's estimates, not provider invoices." + linkNote + " (Costs page.)",
			InputSchema: obj(filterProps(windowProps(map[string]any{
				"bucket": map[string]any{
					"type": "string", "enum": []string{"auto", "hour", "day"},
					"description": "Bucket size (UTC). Default auto: hour for ranges up to 48 hours, else day. 'hour' needs a range of at most 7 days.",
				},
			}))),
			Run: func(ctx context.Context, org string, raw json.RawMessage) (any, error) {
				var a struct {
					windowArgs
					filterArgs
					Bucket string `json:"bucket"`
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				f, err := a.filter()
				if err != nil {
					return nil, err
				}
				from, to, label, err := resolveWindow(a.windowArgs, now())
				if err != nil {
					return nil, err
				}
				bucket, err := pickBucket(a.Bucket, to.Sub(from))
				if err != nil {
					return nil, err
				}
				got, err := st.UsageSeries(ctx, org, from, to, bucket, f)
				if err != nil {
					return nil, failed("get_usage_timeseries", err)
				}
				points := fillSeries(got, from, to, bucket)
				totals := UsageRow{Key: "total"}
				for _, p := range points {
					totals.Requests += p.Requests
					totals.Errors += p.Errors
					totals.InputTokens += p.InputTokens
					totals.OutputTokens += p.OutputTokens
					totals.EstimatedCostUSD += p.EstimatedCostUSD
					totals.UnpricedRequests += p.UnpricedRequests
				}
				out := map[string]any{
					"period": label, "from": from.Format(time.RFC3339), "to": to.Format(time.RFC3339),
					"bucket": bucket, "filters": f.asMap(), "buckets": points, "totals": totals,
					"total": len(points), "truncated": false,
				}
				matchedTokens(ctx, st, org, f, out)
				return ln.add(out, "url", pageAnalytics), nil
			},
		},
		{
			Name: "get_reliability",
			Description: "Errors, failovers and latency from router0's request log for a period. Returns: `summary` (requests, errors, error_rate, " +
				"failover_requests = requests where more than one provider key was tried or skipped, how many of those were recovered_by_failover or failed_after_failover, " +
				"and p50/p90/p95/p99 end-to-end latency in ms of successful requests); `final_errors` (what callers received, by error code and HTTP status); " +
				"`providers` (per provider: successful, failed and skipped attempts and latency percentiles of successful attempts); and `attempt_failures` " +
				"(per provider and error type: rate_limit, insufficient_credits, auth, model_unavailable, bad_request, transient; or the skip reason when a key was skipped, e.g. rate_limited, credits_exhausted, budget_exhausted); " +
				"`models` (requests that ended in an error per 'model @ provider', most errors first; provider 'none' = nothing could serve it) and `attempt_details` " +
				"(failed/skipped upstream attempts per provider, provider model, error type, HTTP status and provider error code, with how many requests a later attempt recovered, " +
				"and `error_message`: the provider's own error text from the group's latest attempt, e.g. which parameter it rejected). " +
				"Time window: a named `period` (default 7d here; 'yesterday' for yesterday) or a custom `from`/`to` range (max 92 days). Narrow with `token`, `model`, `provider` (the attempt's provider for attempt lists) or `alias`. " +
				"Use for 'which model failed most yesterday', 'is provider X failing', 'why are requests erroring', 'how often do we fail over'. For latency per model use get_latency. " +
				"Each list holds at most `limit` rows (default 20, at most 50); `total` gives each list's full row count and `truncated` is true when any list was cut. " +
				"Prompts are not stored; provider error messages are stored truncated (500 chars) with key-like strings redacted." + linkNote + " (Analytics page; `requests_url` is the Requests page with each failover trail.)",
			InputSchema: obj(filterProps(windowProps(map[string]any{
				"limit": limitProp("rows per list"),
			}))),
			Run: func(ctx context.Context, org string, raw json.RawMessage) (any, error) {
				var a struct {
					windowArgs
					filterArgs
					Limit int `json:"limit"`
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				if err := checkLimit(&a.Limit, defaultLimit, maxLimit); err != nil {
					return nil, err
				}
				if a.Period == "" && strings.TrimSpace(a.From) == "" && strings.TrimSpace(a.To) == "" {
					a.Period = "7d"
				}
				from, to, label, err := resolveWindow(a.windowArgs, now())
				if err != nil {
					return nil, err
				}
				f, err := a.filter()
				if err != nil {
					return nil, err
				}
				res, err := st.Reliability(ctx, org, from, to, f, a.Limit)
				if err != nil {
					return nil, failed("get_reliability", err)
				}
				if res.Models == nil {
					res.Models = []ModelReliability{}
				}
				if res.AttemptDetails == nil {
					res.AttemptDetails = []analytics.Failure{}
				}
				if res.FinalErrors == nil {
					res.FinalErrors = []FinalError{}
				}
				if res.Providers == nil {
					res.Providers = []ProviderReliability{}
				}
				if res.Failures == nil {
					res.Failures = []AttemptFailure{}
				}
				if res.Total == nil {
					res.Total = map[string]int{}
				}
				if res.Summary.Requests > 0 {
					res.Summary.ErrorRate = round(float64(res.Summary.Errors)/float64(res.Summary.Requests), 4)
				}
				out := map[string]any{
					"period": label, "from": from.Format(time.RFC3339), "to": to.Format(time.RFC3339), "filters": f.asMap(),
					"summary": res.Summary, "final_errors": res.FinalErrors, "providers": res.Providers,
					"attempt_failures": res.Failures, "models": res.Models, "attempt_details": res.AttemptDetails,
					"total": res.Total, "truncated": res.Truncated,
				}
				matchedTokens(ctx, st, org, f, out)
				ln.add(out, "requests_url", pageRequests)
				return ln.add(out, "url", pageAnalytics), nil
			},
		},
		{
			Name: "get_latency",
			Description: "Latency from router0's request log for a period: per model and provider (default), or per model, provider, token (app) or alias, " +
				"the p50 and p95 end-to-end latency of successful requests (`latency_ms`) and the p50/p95 time to first token of streamed requests (`ttft_ms`, " +
				"only streamed requests have it; null when there were none), with request/error counts. Slowest p95 first. " +
				"Use for 'how slow is gemini-4-argon on Mesh?' (model='gemini-4-argon', provider='meshapi'), 'which model is fastest', 'is Anthropic slower than Mesh'. " +
				"Time window: a named `period` (default 7d) or a custom `from`/`to` range (max 92 days). Narrow with `token`, `model`, `provider` or `alias`. " +
				"Latency is measured by router0 from receiving the request to the last byte (streams) or the full response, including failover attempts. " +
				"Returns up to `limit` rows (default 20, at most 50); `total` = rows that matched, `truncated` = more did." + linkNote + " (Analytics page; with group_by=token each row's `url` is that token's analytics page.)",
			InputSchema: obj(filterProps(windowProps(map[string]any{
				"group_by": map[string]any{
					"type": "string", "enum": []string{"model_provider", "model", "provider", "token", "alias"},
					"description": "How to group rows. Default model_provider ('<model> @ <provider>').",
				},
				"limit": limitProp("rows"),
			}))),
			Run: func(ctx context.Context, org string, raw json.RawMessage) (any, error) {
				var a struct {
					windowArgs
					filterArgs
					GroupBy string `json:"group_by"`
					Limit   int    `json:"limit"`
				}
				if err := decode(raw, &a); err != nil {
					return nil, err
				}
				if a.GroupBy == "" {
					a.GroupBy = "model_provider"
				}
				switch a.GroupBy {
				case "model_provider", "model", "provider", "token", "alias":
				default:
					return nil, userError("group_by must be one of: model_provider, model, provider, token, alias")
				}
				if err := checkLimit(&a.Limit, defaultLimit, maxLimit); err != nil {
					return nil, err
				}
				if a.Period == "" && strings.TrimSpace(a.From) == "" && strings.TrimSpace(a.To) == "" {
					a.Period = "7d"
				}
				f, err := a.filter()
				if err != nil {
					return nil, err
				}
				from, to, label, err := resolveWindow(a.windowArgs, now())
				if err != nil {
					return nil, err
				}
				rows, _, err := st.Latency(ctx, org, from, to, a.GroupBy, f, 0)
				if err != nil {
					return nil, failed("get_latency", err)
				}
				type row struct {
					Key              string                `json:"key"`
					Requests         int64                 `json:"requests"`
					Errors           int64                 `json:"errors"`
					StreamedRequests int64                 `json:"streamed_requests"`
					LatencyMs        analytics.Percentiles `json:"latency_ms"`
					TTFTMs           analytics.Percentiles `json:"ttft_ms"`
					URL              string                `json:"url,omitempty"`
				}
				out := make([]row, 0, len(rows))
				for _, r := range rows {
					out = append(out, row{Key: r.Key, Requests: r.Requests, Errors: r.Errors, StreamedRequests: r.StreamedRequests, LatencyMs: r.LatencyMs, TTFTMs: r.TTFTMs})
				}
				p95 := func(p analytics.Percentiles) int64 {
					if p.P95 == nil {
						return -1
					}
					return *p.P95
				}
				sort.SliceStable(out, func(i, j int) bool { return p95(out[i].LatencyMs) > p95(out[j].LatencyMs) })
				total := len(out)
				if total > a.Limit {
					out = out[:a.Limit]
				}
				if a.GroupBy == "token" {
					tl := tokenLinks(ctx, st, ln, org)
					for i := range out {
						out[i].URL = tl[out[i].Key]
					}
				}
				res := map[string]any{
					"period": label, "from": from.Format(time.RFC3339), "to": to.Format(time.RFC3339), "filters": f.asMap(),
					"group_by": a.GroupBy, "rows": out, "total": total, "truncated": total > len(out),
				}
				matchedTokens(ctx, st, org, f, res)
				return ln.add(res, "url", pageAnalytics), nil
			},
		},
	}
}

// period resolves a named window to [from, to) in UTC.
func period(name string, now time.Time) (time.Time, time.Time, error) {
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	switch name {
	case "today":
		return day, now, nil
	case "yesterday":
		return day.AddDate(0, 0, -1), day, nil
	case "7d":
		return now.AddDate(0, 0, -7), now, nil
	case "30d":
		return now.AddDate(0, 0, -30), now, nil
	case "this_month":
		return month, now, nil
	case "last_month":
		return month.AddDate(0, -1, 0), month, nil
	}
	return time.Time{}, time.Time{}, userError("period must be one of: today, yesterday, 7d, 30d, this_month, last_month")
}
