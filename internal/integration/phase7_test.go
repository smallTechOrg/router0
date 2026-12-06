//go:build integration

package integration

import (
	"math/rand"
	"strconv"
	"strings"
	"testing"

	"github.com/zer0-router/zer0/internal/routing"
	"github.com/zer0-router/zer0/internal/testutil/mockprovider"
)

// Phase 7 (SMA-129): multi-step alias routing.

// p7fixture: Groq (key per argument), OpenRouter and Mesh keys, catalogs warm.
func p7fixture(t *testing.T, groqKey string) (*env, *tenant, string) {
	t.Helper()
	e := newEnv(t)
	tn := e.newTenant("p7")
	tn.addKey("groq", groqKey, "groq-a")
	tn.addKey("openrouter", "mock-ok-or", "or-a")
	tn.addKey("meshapi", "rsk_mock-ok-mesh", "mesh-a")
	tn.waitCatalog("llama-3.3-70b", "groq", "openrouter", "meshapi")
	tn.waitCatalog("llama-3.1-8b", "groq", "openrouter")
	tok, _ := tn.token("svc")
	return e, tn, tok
}

func (tn *tenant) createAlias(body J) resp {
	tn.e.t.Helper()
	r := tn.api("POST", "/api/aliases", body)
	if r.status != 201 {
		tn.e.t.Fatalf("create alias: %s", r)
	}
	return r
}

func TestPhase7_AliasOrderedFailover(t *testing.T) {
	e, tn, tok := p7fixture(t, "mock-500-g")
	tn.createAlias(J{"alias": "chain", "strategy": "ordered", "capabilities": []string{"chat"}, "steps": []J{
		{"provider": "groq", "model": "llama-3.3-70b"},
		{"provider": "openrouter", "model": "llama-3.1-8b"},
	}})

	r := tn.chat(tok, chatOpts{model: "chain"})
	if r.status != 200 {
		t.Fatalf("chat: %s", r)
	}
	h := r.header
	if h.Get("X-Router0-Alias") != "chain" || h.Get("X-Router0-Alias-Step") != "1" || h.Get("X-Router0-Provider") != "openrouter" ||
		h.Get("X-Router0-Canonical-Model") != "llama-3.1-8b" || h.Get("X-Router0-Model") != "meta-llama/llama-3.1-8b-instruct" {
		t.Fatalf("headers %v", h)
	}
	if got := str(r.json()["model"]); got != "llama-3.1-8b" {
		t.Fatalf("response model %q", got)
	}
	if e.groq.Calls()[len(e.groq.Calls())-1].Model != "llama-3.3-70b-versatile" {
		t.Fatalf("groq not tried first: %+v", e.groq.Calls())
	}
	row := tn.waitLog(h.Get("X-Router0-Request-Id"), 2)
	if str(row["alias"]) != "chain" || num(row["alias_step"]) != 1 || str(row["canonical_model"]) != "llama-3.1-8b" {
		t.Fatalf("log row %v", row)
	}
	trail := list(row["trail"])
	if num(dig(trail, 0, "alias_step")) != 0 || str(dig(trail, 0, "outcome")) != "error" ||
		num(dig(trail, 1, "alias_step")) != 1 || str(dig(trail, 1, "outcome")) != "success" {
		t.Fatalf("trail %v", trail)
	}
	if rows := list(tn.api("GET", "/api/requests?alias=chain", nil).json()["requests"]); len(rows) != 1 {
		t.Fatalf("alias filter: %v", rows)
	}

	// Streaming takes the same path.
	r = tn.chat(tok, chatOpts{model: "chain", stream: true})
	if r.status != 200 || r.header.Get("X-Router0-Alias-Step") != "1" || parseSSE(r.body).contentChunks() != 3 {
		t.Fatalf("stream: %s %v", r, r.header)
	}

	// Both steps failing: the error carries the alias header and a trail with steps.
	tn.api("PUT", "/api/aliases/chain", J{"steps": []J{{"provider": "groq", "model": "llama-3.3-70b"}, {"provider": "groq", "model": "llama-3.1-8b"}}})
	r = tn.chat(tok, chatOpts{model: "chain"})
	if r.status != 503 || r.header.Get("X-Router0-Alias") != "chain" || r.header.Get("X-Router0-Alias-Step") != "" {
		t.Fatalf("all fail: %s %v", r, r.header)
	}
	if steps := list(dig(r.json(), "error", "router0", "attempts")); len(steps) != 2 || num(dig(steps, 1, "alias_step")) != 1 {
		t.Fatalf("error trail %v", steps)
	}

	// A plain model still behaves exactly as before: no alias headers.
	r = tn.chat(tok, chatOpts{model: "llama-3.1-8b"})
	if r.status != 200 || r.header.Get("X-Router0-Alias") != "" || r.header.Get("X-Router0-Alias-Step") != "" {
		t.Fatalf("plain model: %s %v", r, r.header)
	}
	row = tn.waitLog(r.header.Get("X-Router0-Request-Id"), 1)
	if row["alias"] != nil || row["alias_step"] != nil {
		t.Fatalf("plain row %v", row)
	}
}

func TestPhase7_AliasRoundRobinSpread(t *testing.T) {
	_, tn, tok := p7fixture(t, "mock-ok-g")
	tn.createAlias(J{"alias": "rr", "strategy": "round_robin", "steps": []J{
		{"provider": "groq", "model": "llama-3.3-70b"},
		{"provider": "openrouter", "model": "llama-3.1-8b"},
		{"provider": nil, "model": "mistral-7b"},
	}})
	counts := map[string]int{}
	var seq []string
	for i := 0; i < 12; i++ {
		r := tn.chat(tok, chatOpts{model: "rr"})
		if r.status != 200 {
			t.Fatalf("chat %d: %s", i, r)
		}
		s := r.header.Get("X-Router0-Alias-Step")
		counts[s]++
		seq = append(seq, s)
	}
	if counts["0"] != 4 || counts["1"] != 4 || counts["2"] != 4 {
		t.Fatalf("spread %v (sequence %v)", counts, seq)
	}
	for i := 1; i < len(seq); i++ {
		a, _ := strconv.Atoi(seq[i-1])
		b, _ := strconv.Atoi(seq[i])
		if b != (a+1)%3 {
			t.Fatalf("not rotating: %v", seq)
		}
	}
}

func TestPhase7_AliasWeightedSplit(t *testing.T) {
	routing.RegisterStrategy(routing.NewWeighted(rand.New(rand.NewSource(20261206))))
	t.Cleanup(func() { routing.RegisterStrategy(routing.NewWeighted(nil)) })
	_, tn, tok := p7fixture(t, "mock-ok-g")
	tn.createAlias(J{"alias": "split", "strategy": "weighted", "steps": []J{
		{"provider": "groq", "model": "llama-3.3-70b", "weight": 80},
		{"provider": "openrouter", "model": "llama-3.1-8b", "weight": 20},
		{"provider": "meshapi", "model": "llama-3.3-70b", "weight": 0},
	}})
	counts := map[string]int{}
	const n = 100
	for i := 0; i < n; i++ {
		r := tn.chat(tok, chatOpts{model: "split"})
		if r.status != 200 {
			t.Fatalf("chat %d: %s", i, r)
		}
		counts[r.header.Get("X-Router0-Alias-Step")]++
	}
	if counts["2"] != 0 || counts["0"] < 70 || counts["0"] > 90 || counts["0"]+counts["1"] != n {
		t.Fatalf("split %v, want about 80/20 and none on the weight-0 step", counts)
	}
	t.Logf("weighted 80/20 split over %d requests: %v", n, counts)
}

func TestPhase7_AliasCapabilities(t *testing.T) {
	e, tn, tok := p7fixture(t, "mock-ok-g")
	img := J{"model": "chatonly", "messages": []J{{"role": "user", "content": []J{
		{"type": "text", "text": "what is this"},
		{"type": "image_url", "image_url": J{"url": "data:image/png;base64,iVBORw0KGgo="}},
	}}}}
	tn.createAlias(J{"alias": "chatonly", "capabilities": []string{"chat"}, "steps": []J{{"model": "llama-3.3-70b"}}})
	before := len(e.groq.Calls()) + len(e.or.Calls()) + len(e.mesh.Calls())
	r := e.do("POST", "/v1/chat/completions", tok, img, nil)
	if r.status != 400 || str(dig(r.json(), "error", "code")) != "capability_not_supported" ||
		!strings.Contains(str(dig(r.json(), "error", "message")), "vision") || r.header.Get("X-Router0-Alias") != "chatonly" {
		t.Fatalf("image to chat-only alias: %s", r)
	}
	tools := J{"model": "chatonly", "messages": []J{{"role": "user", "content": "hi"}},
		"tools": []J{{"type": "function", "function": J{"name": "f", "parameters": J{"type": "object"}}}}}
	if r := e.do("POST", "/v1/chat/completions", tok, tools, nil); r.status != 400 || str(dig(r.json(), "error", "code")) != "capability_not_supported" {
		t.Fatalf("tools to chat-only alias: %s", r)
	}
	jsonReq := J{"model": "chatonly", "messages": []J{{"role": "user", "content": "hi"}}, "response_format": J{"type": "json_object"}}
	if r := e.do("POST", "/v1/chat/completions", tok, jsonReq, nil); r.status != 400 {
		t.Fatalf("json to chat-only alias: %s", r)
	}
	if after := len(e.groq.Calls()) + len(e.or.Calls()) + len(e.mesh.Calls()); after != before {
		t.Fatalf("a rejected request reached a provider (%d -> %d calls)", before, after)
	}

	// Configuration time: Mesh's listing says text-only input, so a Mesh step
	// on a vision alias is rejected; an any-provider step is accepted with a
	// warning (Groq's support is unknown, Mesh lacks it).
	r = tn.api("POST", "/api/aliases", J{"alias": "eyes", "capabilities": []string{"chat", "vision"},
		"steps": []J{{"provider": "meshapi", "model": "llama-3.3-70b"}}})
	if r.status != 422 || str(dig(r.json(), "error", "code")) != "capability_not_supported" {
		t.Fatalf("vision on mesh step: %s", r)
	}
	r = tn.createAlias(J{"alias": "eyes", "capabilities": []string{"chat", "vision"}, "steps": []J{{"model": "llama-3.3-70b"}}})
	if w := list(r.json()["warnings"]); len(w) == 0 {
		t.Fatalf("want warnings: %s", r)
	}
	// Request time: Mesh (vision no) is skipped, Groq and OpenRouter (unknown) are used.
	img["model"] = "eyes"
	meshBefore := len(e.mesh.Calls())
	r = e.do("POST", "/v1/chat/completions", tok, img, map[string]string{"X-Router0-Providers": "meshapi,groq"})
	if r.status != 200 || r.header.Get("X-Router0-Provider") != "groq" {
		t.Fatalf("vision via eyes: %s %v", r, r.header)
	}
	if len(e.mesh.Calls()) != meshBefore {
		t.Fatal("mesh (no vision) was called")
	}
	// Only Mesh allowed by the override: every step is skipped for vision -> 404 with a clear message.
	r = e.do("POST", "/v1/chat/completions", tok, img, map[string]string{"X-Router0-Providers": "meshapi"})
	if r.status != 404 || str(dig(r.json(), "error", "code")) != "model_not_found" {
		t.Fatalf("no capable step: %s", r)
	}
	// An embedding alias's steps must be embedding models (SMA-160; chat
	// requests to embedding aliases are covered in phase9_test.go).
	if r := tn.api("POST", "/api/aliases", J{"alias": "vecs", "capabilities": []string{"embedding"}, "steps": []J{{"model": "llama-3.3-70b"}}}); r.status != 422 ||
		str(dig(r.json(), "error", "code")) != "model_not_offered" || !strings.Contains(str(dig(r.json(), "error", "message")), "not an embedding model") {
		t.Fatalf("embedding alias with a chat step: %s", r)
	}
}

func TestPhase7_AliasAPI(t *testing.T) {
	e, tn, _ := p7fixture(t, "mock-ok-g")
	bad := []struct {
		body J
		code string
	}{
		{J{"alias": "x", "steps": []J{}}, "invalid_steps"},
		{J{"alias": "x", "steps": []J{{"provider": "nosuch", "model": "llama-3.3-70b"}}}, "unknown_provider"},
		{J{"alias": "x", "steps": []J{{"provider": "anthropic", "model": "llama-3.3-70b"}}}, "provider_not_configured"},
		{J{"alias": "x", "steps": []J{{"provider": "openrouter", "model": "mistral-7b"}}}, "model_not_offered"},
		{J{"alias": "x", "steps": []J{{"model": "llama-3.3-70b", "weight": -1}}}, "invalid_weight"},
		{J{"alias": "x", "strategy": "weighted", "steps": []J{{"model": "llama-3.3-70b", "weight": 0}}}, "invalid_weight"},
		{J{"alias": "x", "strategy": "fastest", "steps": []J{{"model": "llama-3.3-70b"}}}, "invalid_strategy"},
		{J{"alias": "x", "capabilities": []string{"audio"}, "steps": []J{{"model": "llama-3.3-70b"}}}, "invalid_capabilities"},
		{J{"alias": "llama-3.3-70b", "steps": []J{{"model": "llama-3.1-8b"}}}, "alias_shadows_model"},
		{J{"alias": "Bad Name", "steps": []J{{"model": "llama-3.1-8b"}}}, "invalid_alias"},
	}
	for _, c := range bad {
		r := tn.api("POST", "/api/aliases", c.body)
		if r.status != 422 || str(dig(r.json(), "error", "code")) != c.code {
			t.Errorf("%v: want 422 %s, got %s", c.body, c.code, r)
		}
	}
	r := tn.createAlias(J{"alias": "Team-Fast", "description": "fast lane", "capabilities": []string{"tools"}, "strategy": "ordered",
		"steps": []J{{"provider": "groq", "model": "llama-3.3-70b-versatile"}, {"model": "llama-3.1-8b"}}})
	j := r.json()
	if str(j["alias"]) != "team-fast" || str(j["canonical_model"]) != "llama-3.3-70b" ||
		str(dig(j, "steps", 0, "model")) != "llama-3.3-70b" || dig(j, "steps", 1, "provider") != nil || num(dig(j, "steps", 1, "weight")) != 1 {
		t.Fatalf("created %s", r)
	}
	if r := tn.api("POST", "/api/aliases", J{"alias": "team-fast", "steps": []J{{"model": "llama-3.1-8b"}}}); r.status != 409 {
		t.Fatalf("duplicate: %s", r)
	}
	if r := tn.api("GET", "/api/aliases/team-fast", nil); r.status != 200 || str(r.json()["description"]) != "fast lane" {
		t.Fatalf("get: %s", r)
	}
	r = tn.api("PUT", "/api/aliases/team-fast", J{"strategy": "weighted", "steps": []J{{"provider": "openrouter", "model": "llama-3.1-8b", "weight": 3}}})
	if r.status != 200 || str(r.json()["strategy"]) != "weighted" || len(list(r.json()["steps"])) != 1 || str(r.json()["description"]) != "" {
		t.Fatalf("replace: %s", r)
	}
	if r := tn.api("PUT", "/api/aliases/team-fast", J{"alias": "renamed", "steps": []J{{"model": "llama-3.1-8b"}}}); r.status != 422 {
		t.Fatalf("rename: %s", r)
	}
	if r := tn.api("PUT", "/api/aliases/nope", J{"steps": []J{{"model": "llama-3.1-8b"}}}); r.status != 404 {
		t.Fatalf("replace missing: %s", r)
	}
	// Legacy single-target body still works.
	if r := tn.api("POST", "/api/aliases", J{"alias": "legacy", "canonical_model": "llama-3.1-8b"}); r.status != 201 || len(list(r.json()["steps"])) != 1 {
		t.Fatalf("legacy: %s", r)
	}
	// Pickers: providers with keys and their chat models with capability flags.
	r = tn.api("GET", "/api/catalog/providers", nil)
	provs := list(r.json()["providers"])
	if r.status != 200 || len(provs) != 3 || len(list(r.json()["strategies"])) != 3 {
		t.Fatalf("providers: %s", r)
	}
	for _, p := range provs {
		if str(dig(p, "provider")) != "meshapi" {
			continue
		}
		for _, m := range list(dig(p, "models")) {
			if str(dig(m, "model")) == "llama-3.3-70b" && dig(m, "capabilities", "vision") != false {
				t.Fatalf("mesh llama vision flag %v", m)
			}
		}
	}
	// Members read but cannot write.
	mem := tn.newMember()
	if r := mem.api("GET", "/api/aliases", nil); r.status != 200 || len(list(r.json()["aliases"])) != 2 {
		t.Fatalf("member list: %s", r)
	}
	for _, c := range []struct{ m, p string }{{"POST", "/api/aliases"}, {"PUT", "/api/aliases/legacy"}, {"DELETE", "/api/aliases/legacy"}} {
		if r := mem.api(c.m, c.p, J{"alias": "m", "steps": []J{{"model": "llama-3.1-8b"}}}); r.status != 403 {
			t.Fatalf("member %s %s: %s", c.m, c.p, r)
		}
	}
	// Another org cannot see it.
	other := e.newTenant("p7-other")
	if r := other.api("GET", "/api/aliases/legacy", nil); r.status != 404 {
		t.Fatalf("cross-org: %s", r)
	}
	if r := tn.api("DELETE", "/api/aliases/legacy", nil); r.status != 204 {
		t.Fatalf("delete: %s", r)
	}
	if r := tn.api("DELETE", "/api/aliases/legacy", nil); r.status != 404 {
		t.Fatalf("delete again: %s", r)
	}
}

func TestPhase7_AliasTokenAllowlist(t *testing.T) {
	_, tn, _ := p7fixture(t, "mock-ok-g")
	tn.createAlias(J{"alias": "duo", "steps": []J{{"provider": "groq", "model": "llama-3.3-70b"}, {"provider": "openrouter", "model": "llama-3.1-8b"}}})
	mk := func(name string, allowed []string) string {
		tok, id := tn.token(name)
		if r := tn.api("PATCH", "/api/tokens/"+id, J{"allowed_models": allowed}); r.status != 200 {
			t.Fatalf("allowlist: %s", r)
		}
		return tok
	}
	cases := []struct {
		allowed []string
		model   string
		want    int
	}{
		{[]string{"duo"}, "duo", 200},                           // alias name on the list
		{[]string{"duo"}, "llama-3.3-70b", 403},                 // the alias does not unlock its models
		{[]string{"llama-3.3-70b"}, "duo", 403},                 // one step model is not enough
		{[]string{"llama-3.3-70b", "llama-3.1-8b"}, "duo", 200}, // every step model (as before for single-target aliases)
		{[]string{"llama-3.3-70b"}, "llama-3.3-70b", 200},       // plain models unchanged
	}
	for i, c := range cases {
		tok := mk("allow-"+strconv.Itoa(i), c.allowed)
		if r := tn.chat(tok, chatOpts{model: c.model}); r.status != c.want {
			t.Errorf("allowed %v model %s: got %s", c.allowed, c.model, r)
		}
	}
	// /v1/models lists the alias with its steps for a token that may use it.
	tok := mk("allow-list", []string{"duo"})
	r := tn.e.do("GET", "/v1/models", tok, nil, nil)
	data := list(r.json()["data"])
	if len(data) != 1 || str(dig(data, 0, "id")) != "duo" || str(dig(data, 0, "router0", "alias_of")) != "llama-3.3-70b" ||
		len(list(dig(data, 0, "router0", "alias", "steps"))) != 2 {
		t.Fatalf("v1/models: %s", r)
	}
}

var _ = mockprovider.ReplyText
