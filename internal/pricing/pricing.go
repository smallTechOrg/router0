// Package pricing turns token counts into router0's cost estimate and records
// where the price came from. Order (first available wins):
//
//  1. provider: the cost the provider reported in its response;
//  2. catalog:  the per-model list price from the provider's own model listing,
//     stored in the org catalog (org_model_catalog.*_cost_per_mtok);
//  3. table:    router0's built-in table of vendor list prices (this package);
//  4. unknown:  no price anywhere; the cost is recorded as 0 and shown as "unpriced".
//
// A request without tokens (failed before any output) has no source (NULL).
package pricing

import (
	"strings"
	"time"

	"github.com/zer0-router/zer0/internal/catalog"
)

// Source is the request_metadata.cost_source value.
type Source string

const (
	SourceProvider Source = "provider"
	SourceCatalog  Source = "catalog"
	SourceTable    Source = "table"
	SourceUnknown  Source = "unknown"
	SourceNone     Source = "" // no tokens: nothing to price (stored as NULL)
)

// Price is a USD-per-million-token list price. When LongThreshold > 0, a request
// whose input tokens exceed it is billed at the Long prices (prompt-length tiers).
type Price struct {
	In, Out         float64
	LongThreshold   int
	LongIn, LongOut float64
	Until           time.Time // zero = open-ended; the entry applies to requests before Until
}

// Cost prices one request.
func (p Price) Cost(in, out int) float64 {
	pin, pout := p.In, p.Out
	if p.LongThreshold > 0 && in > p.LongThreshold {
		pin, pout = p.LongIn, p.LongOut
	}
	return (float64(in)*pin + float64(out)*pout) / 1e6
}

// Table looks up the built-in list price of a provider model at time at.
// Provider-specific entries ("provider:provider_model_id") win over vendor
// entries keyed by canonical model name, which apply on any provider (a reseller
// such as Mesh API or OpenRouter without a listed price is estimated at the
// vendor's list price).
func Table(provider, providerModelID string, at time.Time) (Price, bool) {
	if p, ok := pick(table[strings.ToLower(provider)+":"+strings.ToLower(providerModelID)], at); ok {
		return p, true
	}
	return pick(table[catalog.Canonicalize(provider, providerModelID)], at)
}

func pick(ps []Price, at time.Time) (Price, bool) {
	for _, p := range ps {
		if p.Until.IsZero() || at.Before(p.Until) {
			return p, true
		}
	}
	return Price{}, false
}

// Estimate is one request's priced cost.
type Estimate struct {
	CostUSD float64
	Source  Source
}

// CatalogPricer returns the catalog price (USD per million tokens) of an org's provider model.
type CatalogPricer func(orgID, provider, providerModelID string) (in, out float64, ok bool)

// Request prices a request. reported is the provider-reported cost (<= 0 = none).
// catalogPrice may be nil.
func Request(orgID, provider, providerModelID string, in, out int, reported float64, at time.Time, catalogPrice CatalogPricer) Estimate {
	if in <= 0 && out <= 0 {
		if reported > 0 {
			return Estimate{CostUSD: reported, Source: SourceProvider}
		}
		return Estimate{Source: SourceNone}
	}
	if reported > 0 {
		return Estimate{CostUSD: reported, Source: SourceProvider}
	}
	if catalogPrice != nil {
		if pin, pout, ok := catalogPrice(orgID, provider, providerModelID); ok {
			return Estimate{CostUSD: Price{In: pin, Out: pout}.Cost(in, out), Source: SourceCatalog}
		}
	}
	if p, ok := Table(provider, providerModelID, at); ok {
		return Estimate{CostUSD: p.Cost(in, out), Source: SourceTable}
	}
	return Estimate{Source: SourceUnknown}
}

func d(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

func flat(in, out float64) []Price { return []Price{{In: in, Out: out}} }

// table holds list prices in USD per million tokens. Sources (checked 2026-12-06):
//   - Anthropic: platform.claude.com/docs/en/about-claude/pricing (base input / output).
//   - Google:    aistudio.google.com/docs/pricing (Standard paid tier, text).
//   - OpenAI:    developers.openai.com/api/docs/pricing (Standard tier, short context).
//   - groq:/nvidia:/google: entries for older models were moved here unchanged
//     from the adapters' static tables (console.groq.com/docs/models,
//     build.nvidia.com/pricing, ai.google.dev/pricing at the time).
//
// A model whose price could not be confirmed is left out (it prices as
// "unknown" unless the provider or its listing gives a price). Cache-read and
// cache-write discounts are not modelled: router0 does not record cached tokens.
var table = map[string][]Price{
	// Anthropic (canonical names; dated ids and Mesh's "anthropic/claude-x.y" canonicalise to these).
	"claude-fable-5-2":  flat(8, 40),
	"claude-mythos-5-2": flat(8, 40),
	"claude-fable-5-1":  flat(10, 50),
	"claude-mythos-5-1": flat(10, 50),
	"claude-fable-5":    flat(10, 50),
	"claude-mythos-5":   flat(10, 50),
	"claude-opus-5-5":   flat(4, 20),
	"claude-opus-5":     flat(5, 25),
	"claude-opus-4-8":   flat(5, 25),
	"claude-opus-4-7":   flat(5, 25),
	"claude-opus-4-6":   flat(5, 25),
	"claude-opus-4-5":   flat(5, 25),
	"claude-opus-4-1":   flat(15, 75),
	"claude-opus-4":     flat(15, 75),
	"claude-sonnet-5-5": flat(2, 10),
	"claude-sonnet-5":   flat(2, 10),
	"claude-sonnet-4-6": flat(3, 15),
	"claude-sonnet-4-5": flat(3, 15),
	"claude-sonnet-4":   flat(3, 15),
	"claude-haiku-5-5":  {{In: 0.10, Out: 0.50, LongThreshold: 100000, LongIn: 0.50, LongOut: 2.50}},
	"claude-haiku-4-5":  flat(1, 5),

	// Google Gemini.
	"gemini-4-carbon":              flat(4, 20),
	"gemini-4-neon":                flat(3, 15),
	"gemini-4-hydrogen":            flat(1.50, 7.50),
	"gemini-4-argon":               flat(4, 20), // deprecated; served as Gemini 4 Carbon at Carbon rates after 2026-12-15 (same price)
	"gemini-3.8-flash":             {{In: 0.75, Out: 3.75, Until: d("2027-01-01")}, {In: 1.50, Out: 7.50}},
	"gemini-3.6-flash":             {{In: 0.75, Out: 3.75, Until: d("2027-01-01")}, {In: 1.50, Out: 7.50}},
	"gemini-3.1-pro-preview":       {{In: 2, Out: 12, LongThreshold: 200000, LongIn: 4, LongOut: 18}},
	"gemini-3-flash-preview":       flat(0.50, 3), // text/image/video input
	"gemini-3.5-flash-lite":        flat(0.30, 2.50),
	"gemini-3.1-flash-lite":        flat(0.25, 1.50), // text/image/video input
	"gemini-2.5-flash-lite":        flat(0.10, 0.40), // text/image/video input
	"google:gemini-2.0-flash":      flat(0.10, 0.40),
	"google:gemini-2.0-flash-lite": flat(0.075, 0.30),
	"google:gemini-1.5-flash":      flat(0.075, 0.30),
	"google:gemini-1.5-flash-8b":   flat(0.0375, 0.15),
	"google:gemini-1.5-pro":        flat(1.25, 5.00),
	"google:gemini-1.0-pro":        flat(0.50, 1.50),

	// OpenAI (served through Mesh API / OpenRouter).
	"gpt-5":         flat(1.25, 10),
	"gpt-5-mini":    flat(0.25, 2),
	"gpt-5-nano":    flat(0.05, 0.40),
	"gpt-5-pro":     flat(15, 120),
	"gpt-5.1":       flat(1.25, 10),
	"gpt-5.2":       flat(1.75, 14),
	"gpt-5.2-pro":   flat(21, 168),
	"gpt-5.4":       flat(2.50, 15),
	"gpt-5.4-pro":   flat(30, 180),
	"gpt-5.4-mini":  flat(0.75, 4.50),
	"gpt-5.4-nano":  flat(0.20, 1.25),
	"gpt-5.5":       flat(5, 30),
	"gpt-5.5-pro":   flat(30, 180),
	"gpt-5.6-sol":   flat(5, 30),
	"gpt-5.6-terra": flat(2, 12),
	"gpt-5.6-luna":  flat(0.20, 1.20),
	"gpt-4o":        flat(2.50, 10),
	"gpt-4o-mini":   flat(0.15, 0.60),
	"gpt-4.1":       flat(2, 8),
	"gpt-4.1-mini":  flat(0.40, 1.60),
	"o3":            flat(2, 8),

	// OpenAI embedding models (input tokens only; served through Mesh API).
	"text-embedding-3-small": flat(0.02, 0),
	"text-embedding-3-large": flat(0.13, 0),
	"text-embedding-ada-002": flat(0.10, 0),

	// Groq (provider model ids).
	"groq:llama-3.3-70b-versatile":       flat(0.59, 0.79),
	"groq:llama-3.3-70b-specdec":         flat(0.59, 0.99),
	"groq:llama-3.1-70b-versatile":       flat(0.59, 0.79),
	"groq:llama-3.1-8b-instant":          flat(0.05, 0.08),
	"groq:llama3-70b-8192":               flat(0.59, 0.79),
	"groq:llama3-8b-8192":                flat(0.05, 0.08),
	"groq:llama-3.2-90b-vision-preview":  flat(0.90, 0.90),
	"groq:llama-3.2-11b-vision-preview":  flat(0.18, 0.18),
	"groq:llama-3.2-3b-preview":          flat(0.06, 0.06),
	"groq:llama-3.2-1b-preview":          flat(0.04, 0.04),
	"groq:mixtral-8x7b-32768":            flat(0.24, 0.24),
	"groq:gemma2-9b-it":                  flat(0.20, 0.20),
	"groq:gemma-7b-it":                   flat(0.07, 0.07),
	"groq:llama-guard-3-8b":              flat(0.20, 0.20),
	"groq:deepseek-r1-distill-llama-70b": flat(0.75, 0.99),
	"groq:qwen-qwq-32b":                  flat(0.29, 0.39),

	// NVIDIA NIM (provider model ids).
	"nvidia:meta/llama-3.1-405b-instruct":           flat(3.50, 3.50),
	"nvidia:meta/llama-3.1-70b-instruct":            flat(0.35, 0.40),
	"nvidia:meta/llama-3.1-8b-instruct":             flat(0.10, 0.10),
	"nvidia:meta/llama-3.2-90b-vision-instruct":     flat(0.90, 0.90),
	"nvidia:meta/llama-3.2-11b-vision-instruct":     flat(0.20, 0.20),
	"nvidia:mistralai/mistral-7b-instruct-v0.3":     flat(0.06, 0.06),
	"nvidia:mistralai/mixtral-8x7b-instruct-v0.1":   flat(0.24, 0.24),
	"nvidia:mistralai/mixtral-8x22b-instruct-v0.1":  flat(0.40, 0.40),
	"nvidia:google/gemma-2-9b-it":                   flat(0.20, 0.20),
	"nvidia:google/gemma-2-27b-it":                  flat(0.40, 0.40),
	"nvidia:microsoft/phi-3-mini-128k-instruct":     flat(0.10, 0.10),
	"nvidia:microsoft/phi-3-medium-128k-instruct":   flat(0.14, 0.14),
	"nvidia:nvidia/llama-3.1-nemotron-70b-instruct": flat(0.35, 0.40),
	"nvidia:qwen/qwen2.5-72b-instruct":              flat(0.35, 0.40),

	// Together (provider model ids; its listing normally carries prices).
	"together:meta-llama/meta-llama-3.1-70b-instruct-turbo": flat(0.88, 0.88),
	"together:mistralai/mixtral-8x7b-instruct-v0.1":         flat(0.60, 0.60),
}
