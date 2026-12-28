package pricing

// searchCreditUSD is the list price of one search credit per provider.
// Tavily: docs.tavily.com/documentation/api-credits (pay as you go, checked
// 2026-12-29).
var searchCreditUSD = map[string]float64{"tavily": 0.008}

// Search prices one web search. credits is what the provider reported; nil (or
// a negative value) means not reported and counts as 1 (a basic search). The
// source is "table": the credits come from the provider, the price per credit
// is router0's.
func Search(provider string, credits *float64) Estimate {
	price, ok := searchCreditUSD[provider]
	if !ok {
		return Estimate{Source: SourceUnknown}
	}
	n := 1.0
	if credits != nil && *credits >= 0 {
		n = *credits
	}
	return Estimate{CostUSD: n * price, Source: SourceTable}
}
