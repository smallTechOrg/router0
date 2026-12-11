//go:build integration

package integration

import (
	"encoding/base64"
	"encoding/binary"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/zer0-router/zer0/internal/testutil/mockprovider"
)

// Phase 9 (SMA-160): POST /v1/embeddings.

func (tn *tenant) embed(token string, body J, hdr map[string]string) resp {
	tn.e.t.Helper()
	return tn.e.do("POST", "/v1/embeddings", token, body, hdr)
}

func p9fixture(t *testing.T) (*env, *tenant, string, string) {
	t.Helper()
	e := newEnv(t)
	e.mesh.SetModels("mistral/mistral-7b-instruct-v0", "openai/text-embedding-3-small", "mistral/mistral-embed", "acme/fail-embed")
	tn := e.newTenant("p9")
	tn.addKey("meshapi", "rsk_mock-ok-mesh", "mesh-a")
	tn.waitCatalog("mistral-embed", "meshapi")
	tn.waitCatalog("fail-embed", "meshapi")
	tok, id := tn.token("rag0-2026-12")
	return e, tn, tok, id
}

func vectors(t *testing.T, r resp) [][]float64 {
	t.Helper()
	j := r.json()
	if str(j["object"]) != "list" {
		t.Fatalf("object: %s", r)
	}
	var out [][]float64
	for i, d := range list(j["data"]) {
		if str(dig(d, "object")) != "embedding" || int(num(dig(d, "index"))) != i {
			t.Fatalf("data[%d]: %v", i, d)
		}
		var v []float64
		for _, x := range list(dig(d, "embedding")) {
			v = append(v, num(x))
		}
		out = append(out, v)
	}
	return out
}

func TestPhase9_Embeddings(t *testing.T) {
	_, tn, tok, _ := p9fixture(t)

	// A string input, plain model name (provider-specific id accepted too).
	r := tn.embed(tok, J{"model": "text-embedding-3-small", "input": "hello"}, nil)
	if r.status != 200 || r.header.Get("X-Router0-Provider") != "meshapi" || r.header.Get("X-Router0-Model") != "openai/text-embedding-3-small" ||
		r.header.Get("X-Router0-Canonical-Model") != "text-embedding-3-small" || r.header.Get("X-Router0-Attempts") != "1" {
		t.Fatalf("embed: %s %v", r, r.header)
	}
	j := r.json()
	vs := vectors(t, r)
	if len(vs) != 1 || len(vs[0]) != mockprovider.DefaultEmbeddingDims || str(j["model"]) != "text-embedding-3-small" ||
		num(dig(j, "usage", "prompt_tokens")) != 3 || num(dig(j, "usage", "total_tokens")) != 3 {
		t.Fatalf("embed body: %s", r)
	}
	row := tn.waitLog(r.header.Get("X-Router0-Request-Id"), 1)
	// The mock Mesh listing prices input at $0.50 per million tokens (catalog).
	if str(row["kind"]) != "embedding" || num(row["input_tokens"]) != 3 || num(row["output_tokens"]) != 0 ||
		str(row["cost_source"]) != "catalog" || !near(num(row["estimated_cost_usd"]), 3*0.5/1e6) || row["stream"] != false {
		t.Fatalf("embed log row: %v", row)
	}

	// An array of three strings: three vectors, in input order (the mock lists them reversed).
	r = tn.embed(tok, J{"model": "openai/text-embedding-3-small", "input": []string{"a", "b", "c"}}, nil)
	vs = vectors(t, r)
	if r.status != 200 || len(vs) != 3 || num(dig(r.json(), "usage", "prompt_tokens")) != 9 {
		t.Fatalf("array: %s", r)
	}
	for i := range vs {
		if float32(vs[i][1]) != mockprovider.EmbeddingValue(i, 1) {
			t.Fatalf("order: vector %d = %v", i, vs[i])
		}
	}
	// Token arrays.
	if r = tn.embed(tok, J{"model": "mistral-embed", "input": [][]int{{1, 2}, {3}}}, nil); r.status != 200 || len(vectors(t, r)) != 2 {
		t.Fatalf("token arrays: %s", r)
	}
	if r = tn.embed(tok, J{"model": "mistral-embed", "input": []int{1, 2, 3}}, nil); r.status != 200 || len(vectors(t, r)) != 1 {
		t.Fatalf("token ids: %s", r)
	}
	// dimensions is forwarded.
	if r = tn.embed(tok, J{"model": "mistral-embed", "input": "x", "dimensions": 4}, nil); r.status != 200 || len(vectors(t, r)[0]) != 4 {
		t.Fatalf("dimensions: %s", r)
	}
	// base64: little-endian float32s.
	r = tn.embed(tok, J{"model": "mistral-embed", "input": []string{"x", "y"}, "encoding_format": "base64"}, nil)
	if r.status != 200 {
		t.Fatalf("base64: %s", r)
	}
	b, err := base64.StdEncoding.DecodeString(str(dig(r.json(), "data", 1, "embedding")))
	if err != nil || len(b) != 4*mockprovider.DefaultEmbeddingDims ||
		math.Float32frombits(binary.LittleEndian.Uint32(b[4:])) != mockprovider.EmbeddingValue(1, 1) {
		t.Fatalf("base64 vector: %v %v", err, b)
	}

	// Validation errors are rejected before routing.
	for _, c := range []struct {
		body  J
		param string
	}{
		{J{"model": "mistral-embed"}, "input"},
		{J{"model": "mistral-embed", "input": ""}, "input"},
		{J{"model": "mistral-embed", "input": []string{}}, "input"},
		{J{"model": "mistral-embed", "input": []any{"a", 1}}, "input"},
		{J{"model": "mistral-embed", "input": J{"text": "a"}}, "input"},
		{J{"model": "mistral-embed", "input": "a", "dimensions": 0}, "dimensions"},
		{J{"model": "mistral-embed", "input": "a", "encoding_format": "int8"}, "encoding_format"},
	} {
		r := tn.embed(tok, c.body, nil)
		if ej := assertErr(t, r, 400, "invalid_request_error", "invalid_parameter"); str(dig(ej, "error", "param")) != c.param {
			t.Fatalf("%v: %s", c.body, r)
		}
	}
	assertErr(t, tn.embed(tok, J{"input": "a"}, nil), 400, "invalid_request_error", "missing_model")

	// Kinds do not cross: a chat model at /v1/embeddings, an embedding model at chat.
	r = tn.embed(tok, J{"model": "mistral-7b", "input": "a"}, nil)
	if ej := assertErr(t, r, 404, "invalid_request_error", "model_not_found"); !strings.Contains(str(dig(ej, "error", "message")), "not an embedding model") {
		t.Fatalf("chat model as embedding: %s", r)
	}
	r = tn.chat(tok, chatOpts{model: "mistral-embed"})
	if ej := assertErr(t, r, 404, "invalid_request_error", "model_not_found"); !strings.Contains(str(dig(ej, "error", "message")), "not a chat model") {
		t.Fatalf("embedding model as chat: %s", r)
	}

	// /v1/models lists embedding models with their kind; ?kind=embedding only those.
	kinds := map[string]string{}
	for _, d := range list(tn.e.do("GET", "/v1/models?kind=embedding", tok, nil, nil).json()["data"]) {
		kinds[str(dig(d, "id"))] = str(dig(d, "router0", "kind"))
	}
	if kinds["mistral-embed"] != "embedding" || kinds["text-embedding-3-small"] != "embedding" || kinds["mistral-7b"] != "" {
		t.Fatalf("/v1/models?kind=embedding: %v", kinds)
	}

	// Analytics and the request log tell the kinds apart: 6 served embedding
	// requests plus the chat model refused at /v1/embeddings (validation
	// errors are not logged, as for chat).
	// The request log is written asynchronously: wait until all 7 rows are in.
	var a J
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		a = tn.api("GET", "/api/analytics?range=24h&kind=embedding", nil).json()
		if num(dig(a, "totals", "requests")) >= 7 || time.Now().After(deadline) {
			break
		}
	}
	if num(dig(a, "totals", "requests")) != 7 || num(dig(a, "totals", "errors")) != 1 || num(dig(a, "totals", "input_tokens")) != 3+9+6+3+3+6 {
		t.Fatalf("analytics kind=embedding: %v", a["totals"])
	}
	byKind := map[string]float64{}
	for _, g := range list(dig(a, "breakdown", "kind")) {
		byKind[str(dig(g, "key"))] = num(dig(g, "requests"))
	}
	if byKind["embedding"] != 7 || len(byKind) != 1 {
		t.Fatalf("breakdown by kind: %v", dig(a, "breakdown", "kind"))
	}
	if all := tn.api("GET", "/api/analytics?range=24h&group_by=kind", nil); all.status != 200 || len(list(dig(all.json(), "breakdown", "kind"))) != 2 {
		t.Fatalf("group_by=kind: %s", all)
	}
	for _, it := range list(tn.api("GET", "/api/requests?kind=chat", nil).json()["requests"]) {
		if str(dig(it, "kind")) != "chat" {
			t.Fatalf("requests?kind=chat: %v", it)
		}
	}
	assertStatus(t, tn.api("GET", "/api/requests?kind=image", nil), 400)
}

func TestPhase9_EmbeddingAliases(t *testing.T) {
	e, tn, tok, tokID := p9fixture(t)

	// An embedding alias: step 0 always fails (503), step 1 serves.
	tn.createAlias(J{"alias": "vecs", "capabilities": []string{"embedding"}, "strategy": "ordered", "steps": []J{
		{"provider": "meshapi", "model": "fail-embed"}, {"model": "mistral-embed"}}})
	before := len(e.mesh.Calls())
	r := tn.embed(tok, J{"model": "vecs", "input": []string{"a", "b", "c"}}, nil)
	if r.status != 200 || r.header.Get("X-Router0-Alias") != "vecs" || r.header.Get("X-Router0-Alias-Step") != "1" ||
		r.header.Get("X-Router0-Attempts") != "2" || r.header.Get("X-Router0-Model") != "mistral/mistral-embed" || len(vectors(t, r)) != 3 {
		t.Fatalf("alias failover: %s %v", r, r.header)
	}
	if got := len(e.mesh.Calls()) - before; got != 2 {
		t.Fatalf("mesh calls: %d", got)
	}
	if m := str(r.json()["model"]); m != "mistral-embed" {
		t.Fatalf("response model: %q", m)
	}
	row := tn.waitLog(r.header.Get("X-Router0-Request-Id"), 2)
	if str(row["kind"]) != "embedding" || str(row["alias"]) != "vecs" || num(row["alias_step"]) != 1 || str(row["cost_source"]) != "catalog" {
		t.Fatalf("alias log row: %v", row)
	}
	// The failed step's key/model is in transient cooldown; a second request still succeeds.
	if r = tn.embed(tok, J{"model": "vecs", "input": "a"}, nil); r.status != 200 {
		t.Fatalf("second alias request: %s", r)
	}

	// Chat to an embedding alias and embeddings to a chat alias: 400 capability_not_supported.
	r = tn.chat(tok, chatOpts{model: "vecs"})
	assertErr(t, r, 400, "invalid_request_error", "capability_not_supported")
	tn.createAlias(J{"alias": "talk", "steps": []J{{"model": "mistral-7b"}}})
	r = tn.embed(tok, J{"model": "talk", "input": "a"}, nil)
	if ej := assertErr(t, r, 400, "invalid_request_error", "capability_not_supported"); !strings.Contains(str(dig(ej, "error", "message")), "chat alias") {
		t.Fatalf("embedding via chat alias: %s", r)
	}

	// Saving: embedding cannot be mixed with chat capabilities, and steps must be embedding models.
	if r := tn.api("POST", "/api/aliases", J{"alias": "mix", "capabilities": []string{"embedding", "chat"}, "steps": []J{{"model": "mistral-embed"}}}); r.status != 422 ||
		str(dig(r.json(), "error", "code")) != "invalid_capabilities" {
		t.Fatalf("mixed capabilities: %s", r)
	}
	if r := tn.api("POST", "/api/aliases", J{"alias": "mix", "steps": []J{{"model": "mistral-embed"}}}); r.status != 422 ||
		!strings.Contains(str(dig(r.json(), "error", "message")), "not a chat model") {
		t.Fatalf("chat alias with an embedding step: %s", r)
	}
	// An alias may not shadow an embedding model name.
	if r := tn.api("POST", "/api/aliases", J{"alias": "mistral-embed", "capabilities": []string{"embedding"}, "steps": []J{{"model": "text-embedding-3-small"}}}); r.status != 422 ||
		str(dig(r.json(), "error", "code")) != "alias_shadows_model" {
		t.Fatalf("shadowing an embedding model: %s", r)
	}

	// /v1/models lists the embedding alias with kind embedding; the editor lists embedding models.
	var vecs any
	for _, d := range list(tn.e.do("GET", "/v1/models", tok, nil, nil).json()["data"]) {
		if str(dig(d, "id")) == "vecs" {
			vecs = d
		}
	}
	if str(dig(vecs, "router0", "kind")) != "embedding" || str(dig(vecs, "router0", "alias_of")) != "fail-embed" {
		t.Fatalf("/v1/models vecs: %v", vecs)
	}
	pm := tn.api("GET", "/api/catalog/providers", nil).json()
	embKinds := 0
	for _, p := range list(pm["providers"]) {
		for _, m := range list(dig(p, "models")) {
			if str(dig(m, "kind")) == "embedding" {
				embKinds++
			}
		}
	}
	if embKinds != 3 {
		t.Fatalf("/api/catalog/providers embedding models: %d %v", embKinds, pm)
	}

	// Allowlists apply as for chat.
	assertStatus(t, tn.api("PATCH", "/api/tokens/"+tokID, J{"allowed_models": []string{"mistral-embed"}}), 200)
	waitFor(t, 5*time.Second, "allowlist", func() bool {
		return tn.embed(tok, J{"model": "text-embedding-3-small", "input": "a"}, nil).status == 403
	})
	if r := tn.embed(tok, J{"model": "mistral-embed", "input": "a"}, nil); r.status != 200 {
		t.Fatalf("allowed model: %s", r)
	}
	assertErr(t, tn.embed(tok, J{"model": "vecs", "input": "a"}, nil), 403, "invalid_request_error", "model_not_allowed")
}
