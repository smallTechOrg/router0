//go:build integration

package integration

import (
	"math"
	"testing"
)

// Phase 8 (SMA-159): cost provenance, time to first token, the Analytics API.

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestPhase8_CostSourceTTFTAndAnalytics(t *testing.T) {
	e := newEnv(t)
	tn := e.newTenant("p8")
	tn.addKey("meshapi", "rsk_mock-ok-mesh", "mesh-a")
	tn.addKey("anthropic", "mock-ok-anth", "anth-a")
	tn.waitCatalog("mistral-7b", "meshapi")
	tn.waitCatalog("claude-haiku-4-5", "anthropic")
	tok, tokID := tn.token("sales0-2026-12")

	// Mesh API: the mock listing prices every model at $0.50 / $0.80 per million
	// (pricing.*_usd_per_1k strings), so the cost comes from the catalog.
	r := tn.chat(tok, chatOpts{model: "mistral-7b"})
	if r.status != 200 {
		t.Fatalf("mesh chat: %s", r)
	}
	row := tn.waitLog(r.header.Get("X-Router0-Request-Id"), 1)
	if str(row["cost_source"]) != "catalog" || !near(num(row["estimated_cost_usd"]), (12*0.5+7*0.8)/1e6) || row["ttft_ms"] != nil {
		t.Fatalf("mesh row: %v", row)
	}

	// Anthropic's listing has no prices: the built-in table ($1 / $5 for Haiku 4.5).
	// Streamed, so time to first token is recorded.
	r = tn.chat(tok, chatOpts{model: "claude-haiku-4-5", stream: true})
	if r.status != 200 {
		t.Fatalf("anthropic stream: %s", r)
	}
	row = tn.waitLog(r.header.Get("X-Router0-Request-Id"), 1)
	if str(row["cost_source"]) != "table" || !near(num(row["estimated_cost_usd"]), (12*1.0+7*5.0)/1e6) || row["ttft_ms"] == nil {
		t.Fatalf("anthropic row: %v", row)
	}

	// A failure has nothing to price.
	r = tn.chat(tok, chatOpts{model: "no-such-model"})
	if r.status != 404 {
		t.Fatalf("404: %s", r)
	}
	row = tn.waitLog(r.header.Get("X-Router0-Request-Id"), 0)
	if row["cost_source"] != nil {
		t.Fatalf("failed row: %v", row)
	}

	// Analytics: any member can read it.
	member := tn.newMember()
	a := member.api("GET", "/api/analytics?range=24h&group_by=token", nil)
	if a.status != 200 {
		t.Fatalf("analytics: %s", a)
	}
	j := a.json()
	tot := j["totals"].(map[string]any)
	if num(tot["requests"]) != 3 || num(tot["errors"]) != 1 || num(tot["streamed_requests"]) != 1 || dig(tot, "ttft_ms", "p50") == nil ||
		!near(num(tot["estimated_cost_usd"]), (12*0.5+7*0.8)/1e6+(12*1.0+7*5.0)/1e6) || str(j["bucket"]) != "hour" || len(list(j["series"])) < 24 {
		t.Fatalf("analytics totals: %v", j)
	}
	if len(list(dig(j, "breakdown", "token"))) != 1 || str(dig(j, "breakdown", "token", 0, "key")) != "sales0-2026-12" {
		t.Fatalf("by token: %v", dig(j, "breakdown", "token"))
	}
	if len(list(j["latency"])) < 2 || len(list(dig(j, "options", "tokens"))) != 1 {
		t.Fatalf("latency/options: %v %v", j["latency"], j["options"])
	}
	if m := j["month"].(map[string]any); num(m["spend_usd"]) <= 0 || num(m["projected_usd"]) < num(m["spend_usd"]) {
		t.Fatalf("month: %v", m)
	}
	// Filters narrow it.
	if f := member.api("GET", "/api/analytics?range=24h&provider=anthropic", nil).json(); num(dig(f, "totals", "requests")) != 1 {
		t.Fatalf("provider filter: %v", f["totals"])
	}
	assertStatus(t, member.api("GET", "/api/analytics?range=1y", nil), 400)

	// Agent drilldown.
	d := member.api("GET", "/api/analytics/agents/"+tokID+"?range=7d", nil)
	if d.status != 200 {
		t.Fatalf("agent: %s", d)
	}
	dj := d.json()
	if str(dig(dj, "token", "name")) != "sales0-2026-12" || num(dig(dj, "totals", "requests")) != 3 ||
		len(list(dj["recent_failed"])) != 1 || len(list(dj["slowest"])) != 2 || len(list(dj["models"])) < 2 {
		t.Fatalf("agent drilldown: %v", dj)
	}
	assertStatus(t, member.api("GET", "/api/analytics/agents/00000000-0000-0000-0000-000000000000", nil), 404)
	// Another org's member cannot read this org's token.
	other := e.newTenant("p8-other")
	assertStatus(t, other.api("GET", "/api/analytics/agents/"+tokID, nil), 404)
	if o := other.api("GET", "/api/analytics?range=24h", nil).json(); num(dig(o, "totals", "requests")) != 0 {
		t.Fatalf("other org sees data: %v", o["totals"])
	}
}
