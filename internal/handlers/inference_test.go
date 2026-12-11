package handlers

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zer0-router/zer0/internal/auth"
	"github.com/zer0-router/zer0/internal/catalog"
	"github.com/zer0-router/zer0/internal/keys"
	"github.com/zer0-router/zer0/internal/keystate"
	"github.com/zer0-router/zer0/internal/providers"
	"github.com/zer0-router/zer0/internal/routing"
)

// ---- fake provider (registered under unique names so adapters stay untouched) ----

type fakeProv struct {
	name  string
	mu    sync.Mutex
	calls []string // api keys used
	reqs  []providers.ChatRequest
	// behaviour by api key
	complete func(key string) (*providers.ChatResponse, error)
	stream   func(ctx context.Context, key string) (<-chan providers.ChatChunk, error)
}

func (f *fakeProv) Name() string { return f.name }
func (f *fakeProv) Complete(ctx context.Context, req *providers.ChatRequest, key string) (*providers.ChatResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, key+"|"+req.Model)
	f.reqs = append(f.reqs, *req)
	f.mu.Unlock()
	return f.complete(key)
}
func (f *fakeProv) Stream(ctx context.Context, req *providers.ChatRequest, key string) (<-chan providers.ChatChunk, error) {
	f.mu.Lock()
	f.calls = append(f.calls, key+"|"+req.Model)
	f.reqs = append(f.reqs, *req)
	f.mu.Unlock()
	return f.stream(ctx, key)
}
func (f *fakeProv) HealthCheck(ctx context.Context, k string) (*providers.HealthResult, error) {
	return nil, nil
}
func (f *fakeProv) DefaultModels() []string { return nil }
func (f *fakeProv) ListModels(ctx context.Context, k string) ([]providers.ModelInfo, error) {
	return nil, nil
}
func (f *fakeProv) callCount() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.calls) }

type stubResolver struct {
	entries []catalog.Entry
	name    string // requested name that resolves ("" = "llama")
}

func (s stubResolver) Resolve(ctx context.Context, org, req string) ([]catalog.Entry, error) {
	name := s.name
	if name == "" {
		name = "llama"
	}
	if req != name {
		return nil, nil
	}
	return s.entries, nil
}

type stubOrder []string

func (s stubOrder) ProviderOrder(ctx context.Context, org string) ([]string, error) { return s, nil }

type stubKeys map[string][]*keys.ProviderKey

func (s stubKeys) ActiveByOrgProvider(ctx context.Context, org, p string) ([]*keys.ProviderKey, error) {
	return s[p], nil
}

type memStates struct {
	mu    sync.Mutex
	marks []string
}

func (m *memStates) Check(ctx context.Context, k, mm string) (keystate.State, error) {
	return keystate.State{}, nil
}
func (m *memStates) CheckMany(ctx context.Context, p []keystate.KeyModel) (map[keystate.KeyModel]keystate.State, error) {
	return map[keystate.KeyModel]keystate.State{}, nil
}
func (m *memStates) Mark(ctx context.Context, k, mm string, e *providers.ProviderError) error {
	m.mu.Lock()
	m.marks = append(m.marks, k+":"+string(e.Class))
	m.mu.Unlock()
	return nil
}

type verifier struct{}

func (verifier) Verify(ctx context.Context, raw string) (auth.Principal, error) {
	return auth.Principal{OrgID: "org1", TokenID: "tok1", TokenName: "t"}, nil
}

type rig struct {
	srv    *httptest.Server
	a, b   *fakeProv
	states *memStates
}

func pkey(id, label string) *keys.ProviderKey {
	return &keys.ProviderKey{ID: id, Label: label, Status: "active", Ciphertext: []byte(label)}
}

func newRig(t *testing.T, order []string) *rig {
	t.Helper()
	return newRigResolver(t, order, stubResolver{entries: []catalog.Entry{
		{Canonical: "llama", Provider: "fakea", ProviderModelID: "llama-a", Kind: "chat"},
		{Canonical: "llama", Provider: "fakeb", ProviderModelID: "llama-b", Kind: "chat"},
	}})
}

func newRigResolver(t *testing.T, order []string, res stubResolver) *rig {
	t.Helper()
	r := &rig{a: &fakeProv{name: "fakea"}, b: &fakeProv{name: "fakeb"}, states: &memStates{}}
	providers.Register(r.a)
	providers.Register(r.b)
	ex := routing.NewExecutor(routing.Config{States: r.states, MaxAttempts: 8, AttemptTimeout: 5 * time.Second})
	h := NewInferenceHandler(InferenceConfig{
		Resolver: res,
		Priority: stubOrder(order),
		Keys: stubKeys{
			"fakea": {pkey("ka1", "a1"), pkey("ka2", "a2")},
			"fakeb": {pkey("kb1", "b1")},
		},
		Executor:         ex,
		FirstByteTimeout: time.Second,
		Decrypt:          func(k *keys.ProviderKey) (string, error) { return string(k.Ciphertext), nil },
	})
	r.srv = httptest.NewServer(auth.ServiceTokenMiddleware(verifier{})(http.HandlerFunc(h.ChatCompletions)))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *rig) post(t *testing.T, body string, hdr map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("POST", r.srv.URL, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer r0-sk-test")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func okResp(content string) (*providers.ChatResponse, error) {
	return &providers.ChatResponse{ID: "up-1", Model: "llama-a", Content: content, FinishReason: "stop",
		Usage: providers.Usage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}}, nil
}

func pe(class providers.ErrorClass, httpStatus int, ra time.Duration) error {
	return &providers.ProviderError{Class: class, HTTP: httpStatus, Code: "c", RetryAfter: ra, Message: "SENTINEL-BODY"}
}

const body = `{"model":"llama","messages":[{"role":"user","content":"hi SENTINEL-PROMPT"}]}`

func decode(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	defer resp.Body.Close()
	var m map[string]any
	b, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("bad json %q: %v", b, err)
	}
	return m
}

func TestInference_FailoverNonStream(t *testing.T) {
	r := newRig(t, []string{"fakea", "fakeb"})
	r.a.complete = func(key string) (*providers.ChatResponse, error) {
		if key == "a1" {
			return nil, pe(providers.ErrorClassTransient, 503, 0)
		}
		return okResp("hello")
	}
	resp := r.post(t, body, nil)
	h := resp.Header
	m := decode(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d %v", resp.StatusCode, m)
	}
	if m["model"] != "llama" || m["object"] != "chat.completion" {
		t.Fatalf("%v", m)
	}
	if h.Get("X-Router0-Provider") != "fakea" || h.Get("X-Router0-Key") != "a2" || h.Get("X-Router0-Model") != "llama-a" ||
		h.Get("X-Router0-Attempts") != "2" || h.Get("X-Router0-Canonical-Model") != "llama" || !strings.HasPrefix(h.Get("X-Router0-Request-Id"), "r0-") {
		t.Fatalf("headers %v", h)
	}
	if got := m["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"]; got != "hello" {
		t.Fatalf("content %v", got)
	}
	if len(r.states.marks) != 1 || r.states.marks[0] != "ka1:transient" {
		t.Fatalf("marks %v", r.states.marks)
	}
}

func TestInference_ProviderFailoverAndOverride(t *testing.T) {
	r := newRig(t, []string{"fakea", "fakeb"})
	r.a.complete = func(string) (*providers.ChatResponse, error) {
		return nil, pe(providers.ErrorClassRateLimit, 429, 40*time.Second)
	}
	r.b.complete = func(string) (*providers.ChatResponse, error) { return okResp("from b") }
	resp := r.post(t, body, nil)
	if resp.StatusCode != 200 || resp.Header.Get("X-Router0-Provider") != "fakeb" || resp.Header.Get("X-Router0-Attempts") != "3" {
		t.Fatalf("status %d %v", resp.StatusCode, resp.Header)
	}
	resp.Body.Close()

	// override restricts to fakeb: fakea untouched
	before := r.a.callCount()
	resp = r.post(t, body, map[string]string{"X-Router0-Providers": "fakeb"})
	if resp.StatusCode != 200 || r.a.callCount() != before {
		t.Fatalf("status %d, fakea calls %d->%d", resp.StatusCode, before, r.a.callCount())
	}
	resp.Body.Close()

	// unknown override: 400 and no calls at all
	bb := r.b.callCount()
	resp = r.post(t, body, map[string]string{"X-Router0-Providers": "nosuch"})
	m := decode(t, resp)
	if resp.StatusCode != 400 || m["error"].(map[string]any)["code"] != "invalid_provider_override" || r.a.callCount() != before || r.b.callCount() != bb {
		t.Fatalf("%d %v", resp.StatusCode, m)
	}
}

func TestInference_RateLimitedFinalErrorWithTrail(t *testing.T) {
	r := newRig(t, []string{"fakea", "fakeb"})
	r.a.complete = func(key string) (*providers.ChatResponse, error) {
		if key == "a1" {
			return nil, pe(providers.ErrorClassRateLimit, 429, 5*time.Second)
		}
		return nil, pe(providers.ErrorClassRateLimit, 429, 9*time.Second)
	}
	r.b.complete = func(string) (*providers.ChatResponse, error) {
		return nil, pe(providers.ErrorClassInsufficientCredit, 402, 0)
	}
	resp := r.post(t, body, nil)
	m := decode(t, resp)
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "5" {
		t.Fatalf("%d retry-after=%q %v", resp.StatusCode, resp.Header.Get("Retry-After"), m)
	}
	e := m["error"].(map[string]any)
	if e["code"] != "rate_limited" || e["type"] != "rate_limit_error" || e["param"] != nil {
		t.Fatalf("%v", e)
	}
	r0 := e["router0"].(map[string]any)
	trail := r0["attempts"].([]any)
	if len(trail) != 3 || r0["request_id"] != resp.Header.Get("X-Router0-Request-Id") {
		t.Fatalf("%v", r0)
	}
	first := trail[0].(map[string]any)
	if first["provider"] != "fakea" || first["key"] != "a1" || first["outcome"] != "error" || first["class"] != "rate_limit" || first["retry_after_s"] != float64(5) {
		t.Fatalf("%v", first)
	}
	if strings.Contains(mustString(m), "SENTINEL-BODY") {
		t.Fatal("provider body leaked")
	}
}

func mustString(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestInference_ModelNotFoundAndBadInput(t *testing.T) {
	r := newRig(t, []string{"fakea"})
	resp := r.post(t, `{"model":"nope","messages":[{"role":"user","content":"hi"}]}`, nil)
	m := decode(t, resp)
	e := m["error"].(map[string]any)
	if resp.StatusCode != 404 || e["code"] != "model_not_found" || e["param"] != "model" || r.a.callCount() != 0 {
		t.Fatalf("%d %v", resp.StatusCode, m)
	}
	for _, c := range []struct{ body, code string }{
		{`{`, "invalid_json"},
		{`{"messages":[]}`, "missing_model"},
		{`{"model":"llama","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`, "invalid_image"},
		{`{"model":"llama","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:text/plain;base64,aGk="}}]}]}`, "invalid_image"},
		{`{"model":"llama","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png,raw"}}]}]}`, "invalid_image"},
		{`{"model":"llama","messages":[{"role":"user","content":[{"type":"image_url"}]}]}`, "invalid_image"},
		{`{"model":"llama","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"x","format":"wav"}}]}]}`, "unsupported_content"},
		{`{"model":"llama","messages":[{"role":"system","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`, "unsupported_content"},
	} {
		resp := r.post(t, c.body, nil)
		m := decode(t, resp)
		if resp.StatusCode != 400 || m["error"].(map[string]any)["code"] != c.code {
			t.Fatalf("%s: %d %v", c.code, resp.StatusCode, m)
		}
	}
	// no principal
	req, _ := http.NewRequest("POST", r.srv.URL, strings.NewReader(body))
	resp2, _ := http.DefaultClient.Do(req)
	if resp2.StatusCode != 401 {
		t.Fatalf("no auth: %d", resp2.StatusCode)
	}
	resp2.Body.Close()
}

func chunks(items ...providers.ChatChunk) <-chan providers.ChatChunk {
	ch := make(chan providers.ChatChunk, len(items)+1)
	for _, c := range items {
		ch <- c
	}
	close(ch)
	return ch
}

func readSSE(t *testing.T, resp *http.Response) (events []map[string]any, done bool) {
	t.Helper()
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		d := strings.TrimPrefix(line, "data: ")
		if d == "[DONE]" {
			done = true
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(d), &m); err != nil {
			t.Fatalf("bad sse %q", d)
		}
		events = append(events, m)
	}
	return
}

const streamBody = `{"model":"llama","stream":true,"messages":[{"role":"user","content":"hi"}]}`

func TestInference_StreamFailoverBeforeFirstChunk(t *testing.T) {
	r := newRig(t, []string{"fakea", "fakeb"})
	r.a.stream = func(ctx context.Context, key string) (<-chan providers.ChatChunk, error) {
		if key == "a1" {
			return nil, pe(providers.ErrorClassTransient, 503, 0)
		}
		return chunks(
			providers.ChatChunk{ID: "u", Model: "llama-a", Content: "one"},
			providers.ChatChunk{Content: "two"},
			providers.ChatChunk{Content: "three", FinishReason: "stop"},
			providers.ChatChunk{Usage: &providers.Usage{PromptTokens: 4, CompletionTokens: 3, TotalTokens: 7}},
			providers.ChatChunk{Done: true},
		), nil
	}
	resp := r.post(t, streamBody, nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" ||
		resp.Header.Get("X-Router0-Key") != "a2" || resp.Header.Get("X-Router0-Attempts") != "2" {
		t.Fatalf("%d %v", resp.StatusCode, resp.Header)
	}
	events, done := readSSE(t, resp)
	if !done {
		t.Fatal("no [DONE]")
	}
	// client did not ask for usage: 3 content chunks only
	if len(events) != 3 {
		t.Fatalf("events %v", events)
	}
	var text string
	for _, e := range events {
		if e["model"] != "llama" || e["object"] != "chat.completion.chunk" {
			t.Fatalf("%v", e)
		}
		d := e["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
		if c, ok := d["content"].(string); ok {
			text += c
		}
	}
	if text != "onetwothree" {
		t.Fatalf("text %q", text)
	}
	if events[0]["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)["role"] != "assistant" {
		t.Fatal("first chunk missing role")
	}
}

func TestInference_StreamUsageForwardedOnlyWhenAsked(t *testing.T) {
	r := newRig(t, []string{"fakea"})
	r.a.stream = func(ctx context.Context, key string) (<-chan providers.ChatChunk, error) {
		return chunks(providers.ChatChunk{Content: "x"}, providers.ChatChunk{Usage: &providers.Usage{PromptTokens: 1, CompletionTokens: 1, TotalTokens: 2}}, providers.ChatChunk{Done: true}), nil
	}
	resp := r.post(t, `{"model":"llama","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`, nil)
	events, _ := readSSE(t, resp)
	if len(events) != 2 || events[1]["usage"] == nil || len(events[1]["choices"].([]any)) != 0 {
		t.Fatalf("%v", events)
	}
}

func TestInference_StreamInterruptedAfterCommit(t *testing.T) {
	r := newRig(t, []string{"fakea", "fakeb"})
	r.a.stream = func(ctx context.Context, key string) (<-chan providers.ChatChunk, error) {
		return chunks(
			providers.ChatChunk{Content: "one"},
			providers.ChatChunk{Content: "two"},
			providers.ChatChunk{Err: &providers.ProviderError{Class: providers.ErrorClassTransient, Code: "stream_interrupted", Message: "SENTINEL-BODY"}},
		), nil
	}
	r.b.stream = func(ctx context.Context, key string) (<-chan providers.ChatChunk, error) {
		t.Error("no second provider after commit")
		return nil, nil
	}
	resp := r.post(t, streamBody, nil)
	events, done := readSSE(t, resp)
	if !done || len(events) != 3 {
		t.Fatalf("done=%v events=%v", done, events)
	}
	e := events[2]["error"].(map[string]any)
	if e["code"] != "stream_interrupted" || e["type"] != "upstream_error" || strings.Contains(mustString(events), "SENTINEL-BODY") {
		t.Fatalf("%v", e)
	}
	// key marked per classified error
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		r.states.mu.Lock()
		n := len(r.states.marks)
		r.states.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(r.states.marks) != 1 || r.states.marks[0] != "ka1:transient" {
		t.Fatalf("marks %v", r.states.marks)
	}
}

func TestInference_StreamFirstByteTimeoutFailsOver(t *testing.T) {
	r := newRig(t, []string{"fakea", "fakeb"})
	r.a.stream = func(ctx context.Context, key string) (<-chan providers.ChatChunk, error) {
		ch := make(chan providers.ChatChunk)
		go func() { <-ctx.Done(); close(ch) }() // silent upstream until cancelled
		return ch, nil
	}
	r.b.stream = func(ctx context.Context, key string) (<-chan providers.ChatChunk, error) {
		return chunks(providers.ChatChunk{Content: "ok"}, providers.ChatChunk{Done: true}), nil
	}
	start := time.Now()
	resp := r.post(t, streamBody, nil)
	if resp.StatusCode != 200 || resp.Header.Get("X-Router0-Provider") != "fakeb" || resp.Header.Get("X-Router0-Attempts") != "3" {
		t.Fatalf("%d %v", resp.StatusCode, resp.Header)
	}
	resp.Body.Close()
	if time.Since(start) > 4*time.Second {
		t.Fatal("too slow")
	}
}

func TestInference_StreamAllFailBeforeCommitReturnsJSONError(t *testing.T) {
	r := newRig(t, []string{"fakea", "fakeb"})
	fail := func(ctx context.Context, key string) (<-chan providers.ChatChunk, error) {
		return nil, pe(providers.ErrorClassInsufficientCredit, 402, 0)
	}
	r.a.stream, r.b.stream = fail, fail
	resp := r.post(t, streamBody, nil)
	m := decode(t, resp)
	if resp.StatusCode != 402 || m["error"].(map[string]any)["code"] != "insufficient_credits" {
		t.Fatalf("%d %v", resp.StatusCode, m)
	}
}

func TestInference_DropsParamsTheModelRejects(t *testing.T) {
	r := newRigResolver(t, []string{"fakea", "fakeb"}, stubResolver{name: "claude", entries: []catalog.Entry{
		{Canonical: "claude", Provider: "fakea", ProviderModelID: "anthropic/claude-sonnet-5.5", Kind: "chat"},
		{Canonical: "claude", Provider: "fakeb", ProviderModelID: "claude-haiku-4-5", Kind: "chat"},
	}})
	r.a.complete = func(key string) (*providers.ChatResponse, error) {
		if key == "a1" {
			return nil, pe(providers.ErrorClassTransient, 503, 0)
		}
		return okResp("ok")
	}
	r.b.complete = func(key string) (*providers.ChatResponse, error) { return okResp("ok") }
	const req = `{"model":"claude","temperature":0.2,"top_p":0.9,"messages":[{"role":"user","content":"hi"}],
	  "response_format":{"type":"json_schema","json_schema":{"name":"t","schema":{"type":"object","properties":{"c":{"type":"number","minimum":0}},"required":["c"]}}}}`
	resp := r.post(t, req, nil)
	_ = decode(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("X-Router0-Dropped-Params") != "temperature,top_p" {
		t.Fatalf("status %d dropped %q", resp.StatusCode, resp.Header.Get("X-Router0-Dropped-Params"))
	}
	if len(r.a.reqs) != 2 {
		t.Fatalf("calls %v", r.a.calls)
	}
	for _, got := range r.a.reqs {
		if got.Temperature != nil || got.TopP != nil {
			t.Fatalf("sampling forwarded to %s", got.Model)
		}
		if s := mustString(got.ResponseFormat); strings.Contains(s, `"minimum"`) || !strings.Contains(s, `(minimum: 0)`) {
			t.Fatalf("schema not rewritten: %s", s)
		}
	}

	// Haiku 4.5 keeps them, and no header is set.
	resp = r.post(t, req, map[string]string{"X-Router0-Providers": "fakeb"})
	_ = decode(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("X-Router0-Dropped-Params") != "" {
		t.Fatalf("status %d dropped %q", resp.StatusCode, resp.Header.Get("X-Router0-Dropped-Params"))
	}
	if got := r.b.reqs[len(r.b.reqs)-1]; got.Temperature == nil || *got.Temperature != 0.2 || got.TopP == nil {
		t.Fatalf("haiku 4.5 lost sampling: %+v", got)
	}

	// Streaming: the header is set on the committed stream.
	r.a.stream = func(ctx context.Context, key string) (<-chan providers.ChatChunk, error) {
		return chunks(providers.ChatChunk{Content: "x"}, providers.ChatChunk{Done: true}), nil
	}
	resp = r.post(t, strings.Replace(req, `"model":"claude"`, `"model":"claude","stream":true`, 1), map[string]string{"X-Router0-Providers": "fakea"})
	_, _ = readSSE(t, resp)
	if resp.Header.Get("X-Router0-Dropped-Params") != "temperature,top_p" {
		t.Fatalf("stream dropped %q", resp.Header.Get("X-Router0-Dropped-Params"))
	}
}

func TestInference_RelaxesForcedToolChoice(t *testing.T) {
	r := newRigResolver(t, []string{"fakea", "fakeb"}, stubResolver{name: "claude", entries: []catalog.Entry{
		{Canonical: "claude", Provider: "fakea", ProviderModelID: "anthropic/claude-sonnet-5.5", Kind: "chat"},
		{Canonical: "claude", Provider: "fakeb", ProviderModelID: "claude-haiku-5-5", Kind: "chat"},
	}})
	rejection := &providers.ProviderError{Class: providers.ErrorClassBadRequest, HTTP: 400, Code: "invalid_request_error",
		Message: `tool_choice: type "tool" and "any" are not supported for this model.`}
	// fakeb has no compat rule: it rejects a forced tool_choice like Anthropic does.
	r.b.complete = func(key string) (*providers.ChatResponse, error) {
		if tc := r.b.reqs[len(r.b.reqs)-1].ToolChoice; tc != "auto" {
			return nil, rejection
		}
		return okResp("ok")
	}
	r.a.complete = func(key string) (*providers.ChatResponse, error) { return okResp("ok") }
	const req = `{"model":"claude","messages":[{"role":"user","content":"hi"}],
	  "tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],
	  "tool_choice":{"type":"function","function":{"name":"f"}}}`

	// Sonnet 5.5: relaxed by the compat rule before the call.
	resp := r.post(t, req, map[string]string{"X-Router0-Providers": "fakea"})
	_ = decode(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("X-Router0-Dropped-Params") != "tool_choice" {
		t.Fatalf("status %d dropped %q", resp.StatusCode, resp.Header.Get("X-Router0-Dropped-Params"))
	}
	if got := r.a.reqs[len(r.a.reqs)-1]; got.ToolChoice != "auto" || len(got.Tools) != 1 {
		t.Fatalf("sonnet 5.5 request: tool_choice %v tools %d", got.ToolChoice, len(got.Tools))
	}

	// A model without a rule: rejected once, retried with "auto" on the same key.
	n := r.b.callCount()
	resp = r.post(t, req, map[string]string{"X-Router0-Providers": "fakeb"})
	_ = decode(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("X-Router0-Dropped-Params") != "tool_choice" {
		t.Fatalf("status %d dropped %q", resp.StatusCode, resp.Header.Get("X-Router0-Dropped-Params"))
	}
	if r.b.callCount()-n != 2 {
		t.Fatalf("calls %v", r.b.calls[n:])
	}

	// Streaming retry.
	r.b.stream = func(ctx context.Context, key string) (<-chan providers.ChatChunk, error) {
		if tc := r.b.reqs[len(r.b.reqs)-1].ToolChoice; tc != "auto" {
			return nil, rejection
		}
		return chunks(providers.ChatChunk{Content: "x"}, providers.ChatChunk{Done: true}), nil
	}
	resp = r.post(t, strings.Replace(req, `"model":"claude"`, `"model":"claude","stream":true`, 1), map[string]string{"X-Router0-Providers": "fakeb"})
	_, _ = readSSE(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("X-Router0-Dropped-Params") != "tool_choice" {
		t.Fatalf("stream status %d dropped %q", resp.StatusCode, resp.Header.Get("X-Router0-Dropped-Params"))
	}

	// tool_choice "auto" is untouched and other 400s are not retried.
	r.b.complete = func(key string) (*providers.ChatResponse, error) {
		return nil, pe(providers.ErrorClassBadRequest, 400, 0)
	}
	n = r.b.callCount()
	resp = r.post(t, req, map[string]string{"X-Router0-Providers": "fakeb"})
	_ = decode(t, resp)
	if resp.StatusCode != 400 || r.b.callCount()-n != 1 {
		t.Fatalf("status %d calls %v", resp.StatusCode, r.b.calls[n:])
	}
}

func TestInference_RejectsEmptyMessages(t *testing.T) {
	r := newRig(t, []string{"fakea"})
	r.a.complete = func(key string) (*providers.ChatResponse, error) { return okResp("ok") }
	for _, tc := range []struct{ body, param string }{
		{`{"model":"llama","messages":[]}`, "messages"},
		{`{"model":"llama","messages":[{"role":"user","content":""}]}`, "messages[0].content"},
		{`{"model":"llama","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"  \n "}]}`, "messages[1].content"},
		{`{"model":"llama","messages":[{"role":"user","content":[{"type":"text","text":""}]}]}`, "messages[0].content"},
		{`{"model":"llama","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"x"},{"role":"user","content":""}]}`, "messages[2].content"},
	} {
		resp := r.post(t, tc.body, nil)
		m := decode(t, resp)
		e, _ := m["error"].(map[string]any)
		if resp.StatusCode != 400 || e["code"] != "empty_message" || e["param"] != tc.param {
			t.Fatalf("%s: %d %v", tc.body, resp.StatusCode, m)
		}
	}
	if r.a.callCount() != 0 {
		t.Fatalf("an empty request reached the provider: %v", r.a.calls)
	}
	// Empty assistant content with tool calls, and an empty tool result, are fine.
	const ok = `{"model":"llama","messages":[{"role":"user","content":"weather?"},
	  {"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},
	  {"role":"tool","tool_call_id":"c1","content":""},{"role":"user","content":"and?"}]}`
	resp := r.post(t, ok, nil)
	_ = decode(t, resp)
	if resp.StatusCode != 200 || r.a.callCount() != 1 {
		t.Fatalf("valid conversation: %d calls %v", resp.StatusCode, r.a.calls)
	}
}
