package pricing

import (
	"math"
	"testing"
)

func TestSearch(t *testing.T) {
	c := func(v float64) *float64 { return &v }
	cases := []struct {
		name     string
		provider string
		credits  *float64
		want     Estimate
	}{
		{"one credit", "tavily", c(1), Estimate{0.008, SourceTable}},
		{"two credits", "tavily", c(2), Estimate{0.016, SourceTable}},
		{"not reported counts as one", "tavily", nil, Estimate{0.008, SourceTable}},
		{"free", "tavily", c(0), Estimate{0, SourceTable}},
		{"negative counts as not reported", "tavily", c(-1), Estimate{0.008, SourceTable}},
		{"no price", "groq", c(1), Estimate{0, SourceUnknown}},
	}
	for _, tc := range cases {
		got := Search(tc.provider, tc.credits)
		if got.Source != tc.want.Source || math.Abs(got.CostUSD-tc.want.CostUSD) > 1e-12 {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
