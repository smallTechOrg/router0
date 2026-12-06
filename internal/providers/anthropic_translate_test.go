package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func anthFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "anthropic", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func weatherTools() []Tool {
	return []Tool{
		{Type: "function", Function: ToolFunction{Name: "get_weather", Description: "Get weather", Parameters: map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []string{"city"}}}},
		{Type: "function", Function: ToolFunction{Name: "get_time"}},
	}
}

func roundTripRequest() *ChatRequest {
	return &ChatRequest{
		Model: "claude-sonnet-4-5",
		Messages: []ChatMessage{
			{Role: "system", Content: "Be brief."},
			{Role: "developer", Content: "Use tools."},
			{Role: "user", Content: "Weather in Paris and the time?"},
			{Role: "assistant", ToolCalls: []ToolCall{
				{ID: "toolu_P1", Type: "function", Function: ToolCallFunction{Name: "get_weather", Arguments: `{"city": "Paris"}`}},
				{ID: "toolu_P2", Type: "function", Function: ToolCallFunction{Name: "get_time", Arguments: ""}},
			}},
			{Role: "tool", ToolCallID: "toolu_P1", Content: "18C sunny"},
			{Role: "tool", ToolCallID: "toolu_P2", Content: "14:00"},
		},
		Tools:      weatherTools(),
		ToolChoice: "auto",
	}
}

func TestAnthropicTranslateRoundTripGolden(t *testing.T) {
	got, err := buildAnthropicBody(roundTripRequest(), false)
	if err != nil {
		t.Fatal(err)
	}
	want := string(anthFixture(t, "request_roundtrip.golden.json"))
	want = string(json.RawMessage(trimSpace([]byte(want))))
	if string(got) != want {
		t.Fatalf("request body mismatch\n got: %s\nwant: %s", got, want)
	}
}

func TestAnthropicTranslateToolChoiceMappings(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{"auto", `{"type":"auto"}`},
		{"none", `{"type":"none"}`},
		{"required", `{"type":"any"}`},
		{map[string]any{"type": "function", "function": map[string]any{"name": "get_weather"}}, `{"type":"tool","name":"get_weather"}`},
	}
	for _, c := range cases {
		body, err := buildAnthropicBody(&ChatRequest{Model: "m", Messages: []ChatMessage{{Role: "user", Content: "x"}}, Tools: weatherTools(), ToolChoice: c.in}, false)
		if err != nil {
			t.Fatal(err)
		}
		var m struct {
			ToolChoice json.RawMessage `json:"tool_choice"`
		}
		json.Unmarshal(body, &m)
		if string(m.ToolChoice) != c.want {
			t.Errorf("tool_choice %v: got %s want %s", c.in, m.ToolChoice, c.want)
		}
	}
	if _, err := buildAnthropicBody(&ChatRequest{Model: "m", Messages: []ChatMessage{{Role: "user", Content: "x"}}, Tools: weatherTools(), ToolChoice: "bogus"}, false); err == nil {
		t.Error("expected error for bogus tool_choice")
	}
}

func TestAnthropicTranslateDefaultsAndClamp(t *testing.T) {
	hot, neg := 1.7, -0.5
	for _, c := range []struct {
		temp *float64
		want string
	}{{&hot, `"temperature":1`}, {&neg, `"temperature":0`}} {
		b, _ := buildAnthropicBody(&ChatRequest{Model: "m", Messages: []ChatMessage{{Role: "user", Content: "x"}}, Temperature: c.temp, Stop: []string{"END"}}, true)
		s := string(b)
		for _, sub := range []string{`"max_tokens":4096`, c.want, `"stop_sequences":["END"]`, `"stream":true`} {
			if !contains(s, sub) {
				t.Errorf("missing %s in %s", sub, s)
			}
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestAnthropicTranslateBadToolArguments(t *testing.T) {
	_, err := buildAnthropicBody(&ChatRequest{Model: "m", Messages: []ChatMessage{
		{Role: "user", Content: "x"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "a", Type: "function", Function: ToolCallFunction{Name: "f", Arguments: "{not json"}}}},
	}}, false)
	pe, ok := err.(*ProviderError)
	if !ok || pe.Class != ErrorClassBadRequest {
		t.Fatalf("want bad_request ProviderError, got %v", err)
	}
}

func TestAnthropicTranslateMergesSameRole(t *testing.T) {
	b, _ := buildAnthropicBody(&ChatRequest{Model: "m", Messages: []ChatMessage{
		{Role: "user", Content: "a"}, {Role: "user", Content: "b"},
		{Role: "assistant", Content: "c"}, {Role: "assistant", Content: "d"},
	}}, false)
	var r anthropicRequest
	json.Unmarshal(b, &r)
	if len(r.Messages) != 2 || len(r.Messages[0].Content) != 2 || len(r.Messages[1].Content) != 2 {
		t.Fatalf("not merged: %s", b)
	}
}

func TestAnthropicResponseTextAndToolUse(t *testing.T) {
	r, err := parseAnthropicResponse(anthFixture(t, "tool_use_response.json"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Content != "Checking the weather." || r.FinishReason != "tool_calls" || len(r.ToolCalls) != 1 {
		t.Fatalf("%+v", r)
	}
	tc := r.ToolCalls[0]
	if tc.ID != "toolu_01A" || tc.Type != "function" || tc.Function.Name != "get_weather" || tc.Function.Arguments != `{"city":"Paris","unit":"c"}` {
		t.Fatalf("%+v", tc)
	}
	if r.Usage.PromptTokens != 60 || r.Usage.CompletionTokens != 30 || r.Usage.TotalTokens != 90 {
		t.Fatalf("usage %+v", r.Usage)
	}
}

func TestAnthropicStopReasonMapping(t *testing.T) {
	for in, want := range map[string]string{"end_turn": "stop", "stop_sequence": "stop", "max_tokens": "length", "tool_use": "tool_calls"} {
		if got := mapStopReason(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

func anthropicBodyMap(t *testing.T, req *ChatRequest) map[string]any {
	t.Helper()
	b, err := buildAnthropicBody(req, false)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestAnthropicDropsSamplingForNewClaude(t *testing.T) {
	user := []ChatMessage{{Role: "user", Content: "x"}}
	m := anthropicBodyMap(t, &ChatRequest{Model: "claude-sonnet-5-5", Messages: user, Temperature: f64(0.2), TopP: f64(0.9)})
	if _, ok := m["temperature"]; ok {
		t.Fatalf("temperature sent: %v", m)
	}
	if _, ok := m["top_p"]; ok {
		t.Fatalf("top_p sent: %v", m)
	}
	m = anthropicBodyMap(t, &ChatRequest{Model: "claude-haiku-4-5", Messages: user, Temperature: f64(0.2)})
	if m["temperature"] != 0.2 {
		t.Fatalf("haiku 4.5 must keep temperature: %v", m)
	}
}

func TestAnthropicResponseFormat(t *testing.T) {
	user := []ChatMessage{{Role: "system", Content: "Be brief."}, {Role: "user", Content: "x"}}
	var schema map[string]any
	_ = json.Unmarshal([]byte(`{"type":"object","properties":{"confidence":{"type":"number","minimum":0,"maximum":1},"reason":{"type":"string","maxLength":300}},"required":["confidence","reason"]}`), &schema)
	rf := map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "t", "strict": true, "schema": schema}}

	// json_schema on a structured-outputs model -> output_config.format, rewritten.
	m := anthropicBodyMap(t, &ChatRequest{Model: "claude-haiku-5-5", Messages: user, ResponseFormat: rf})
	oc, _ := m["output_config"].(map[string]any)
	f, _ := oc["format"].(map[string]any)
	if f["type"] != "json_schema" {
		t.Fatalf("output_config: %v", m)
	}
	b, _ := json.Marshal(f["schema"])
	if s := string(b); strings.Contains(s, `"minimum"`) || !strings.Contains(s, `"additionalProperties":false`) ||
		!strings.Contains(s, `(maximum: 1, minimum: 0)`) || !strings.Contains(s, `"maxLength":300`) {
		t.Fatalf("schema: %s", s)
	}
	if m["system"] != "Be brief." {
		t.Fatalf("system: %v", m["system"])
	}

	// json_schema on a model without structured outputs -> instruction with the schema.
	m = anthropicBodyMap(t, &ChatRequest{Model: "claude-3-5-sonnet-20241022", Messages: user, ResponseFormat: rf})
	if _, ok := m["output_config"]; ok {
		t.Fatalf("old model got output_config: %v", m)
	}
	if s, _ := m["system"].(string); !strings.HasPrefix(s, "Be brief.\n\nRespond with a single valid JSON value that matches this JSON Schema") || !strings.Contains(s, `"confidence"`) {
		t.Fatalf("system: %q", s)
	}

	// json_object -> instruction.
	m = anthropicBodyMap(t, &ChatRequest{Model: "claude-haiku-5-5", Messages: user, ResponseFormat: map[string]any{"type": "json_object"}})
	if s, _ := m["system"].(string); s != "Be brief.\n\n"+jsonObjectInstruction {
		t.Fatalf("system: %q", s)
	}
	if _, ok := m["output_config"]; ok {
		t.Fatal("json_object must not set output_config")
	}

	// text / absent -> nothing.
	m = anthropicBodyMap(t, &ChatRequest{Model: "claude-haiku-5-5", Messages: user, ResponseFormat: map[string]any{"type": "text"}})
	if _, ok := m["output_config"]; ok || m["system"] != "Be brief." {
		t.Fatalf("text: %v", m)
	}

	// Invalid formats are a bad request before any upstream call.
	for _, bad := range []any{map[string]any{"type": "xml"}, map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "x"}}, "json"} {
		_, err := buildAnthropicBody(&ChatRequest{Model: "claude-haiku-5-5", Messages: user, ResponseFormat: bad}, false)
		pe, ok := err.(*ProviderError)
		if !ok || pe.Class != ErrorClassBadRequest || pe.Code != "invalid_response_format" {
			t.Fatalf("%v: %v", bad, err)
		}
	}
}

func TestStripJSONFences(t *testing.T) {
	cases := map[string]string{
		"```json\n{\"a\": 1}\n```":     `{"a": 1}`,
		"```\n[1,2]\n```":              `[1,2]`,
		"  ```json\n{\"a\":1}```  ":    `{"a":1}`,
		`{"a": 1}`:                     `{"a": 1}`,
		"```json\nnot json\n```":       "```json\nnot json\n```",
		"Here:\n```json\n{}\n```":      "Here:\n```json\n{}\n```",
		"```json\n{}\n```\n```\n{}```": "```json\n{}\n```\n```\n{}```",
	}
	for in, want := range cases {
		if got := stripJSONFences(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}
