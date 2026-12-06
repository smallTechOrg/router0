package pricing

import (
	"math"
	"testing"
	"time"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

var now = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

func TestTableCanonicalAcrossProviders(t *testing.T) {
	for _, c := range []struct{ provider, id string }{
		{"anthropic", "claude-haiku-4-5-20251001"},
		{"meshapi", "anthropic/claude-haiku-4.5"},
		{"openrouter", "anthropic/claude-haiku-4.5"},
	} {
		p, ok := Table(c.provider, c.id, now)
		if !ok || p.In != 1 || p.Out != 5 {
			t.Errorf("%s %s: got %+v ok=%v", c.provider, c.id, p, ok)
		}
	}
	if p, ok := Table("meshapi", "google/gemini-4-argon", now); !ok || p.In != 4 || p.Out != 20 {
		t.Errorf("gemini-4-argon: %+v %v", p, ok)
	}
	if p, ok := Table("meshapi", "openai/gpt-4o", now); !ok || p.In != 2.5 || p.Out != 10 {
		t.Errorf("gpt-4o: %+v %v", p, ok)
	}
	if _, ok := Table("meshapi", "acme/unknown-model", now); ok {
		t.Error("unknown model must not be priced")
	}
	// Provider-specific entries apply only to that provider.
	if _, ok := Table("groq", "llama-3.3-70b-versatile", now); !ok {
		t.Error("groq entry")
	}
	if _, ok := Table("meshapi", "meta-llama/llama-3.3-70b-instruct", now); ok {
		t.Error("groq price must not apply to another provider")
	}
}

func TestTiersAndDates(t *testing.T) {
	p, _ := Table("anthropic", "claude-haiku-5-5", now)
	if !near(p.Cost(100000, 1000), (100000*0.10+1000*0.50)/1e6) {
		t.Errorf("short tier: %v", p.Cost(100000, 1000))
	}
	if !near(p.Cost(100001, 1000), (100001*0.50+1000*2.50)/1e6) {
		t.Errorf("long tier: %v", p.Cost(100001, 1000))
	}
	before, _ := Table("google", "gemini-3.8-flash", now)
	after, _ := Table("google", "gemini-3.8-flash", time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC))
	if before.In != 0.75 || after.In != 1.50 {
		t.Errorf("dated prices: %+v %+v", before, after)
	}
}

func TestRequestOrder(t *testing.T) {
	cat := func(_, provider, id string) (float64, float64, bool) {
		if id == "listed" {
			return 3, 6, true
		}
		return 0, 0, false
	}
	if e := Request("o", "meshapi", "listed", 1000, 1000, 0.5, now, cat); e.Source != SourceProvider || e.CostUSD != 0.5 {
		t.Errorf("provider first: %+v", e)
	}
	if e := Request("o", "meshapi", "listed", 1e6, 1e6, 0, now, cat); e.Source != SourceCatalog || !near(e.CostUSD, 9) {
		t.Errorf("catalog second: %+v", e)
	}
	if e := Request("o", "meshapi", "anthropic/claude-sonnet-5.5", 1e6, 1e6, 0, now, cat); e.Source != SourceTable || !near(e.CostUSD, 12) {
		t.Errorf("table third: %+v", e)
	}
	if e := Request("o", "meshapi", "acme/x", 10, 10, 0, now, cat); e.Source != SourceUnknown || e.CostUSD != 0 {
		t.Errorf("unknown: %+v", e)
	}
	if e := Request("o", "meshapi", "acme/x", 0, 0, 0, now, nil); e.Source != SourceNone {
		t.Errorf("no tokens: %+v", e)
	}
}
