package providers

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestModelFamily(t *testing.T) {
	cases := []struct {
		in           string
		id, tier     string
		major, minor int
		reasoning    bool
	}{
		{"claude-haiku-5-5", "claude-haiku-5-5", "haiku", 5, 5, false},
		{"anthropic/claude-haiku-5.5", "claude-haiku-5-5", "haiku", 5, 5, false},
		{"claude-haiku-4-5-20251001", "claude-haiku-4-5", "haiku", 4, 5, false},
		{"us.anthropic.claude-opus-4-7", "claude-opus-4-7", "opus", 4, 7, false},
		{"claude-sonnet-5", "claude-sonnet-5", "sonnet", 5, 0, false},
		{"claude-fable-5-2", "claude-fable-5-2", "fable", 5, 2, false},
		{"claude-3-5-sonnet-20241022", "claude-3-5-sonnet", "sonnet", 3, 5, false},
		{"claude-3-7-sonnet-latest", "claude-3-7-sonnet", "sonnet", 3, 7, false},
		{"anthropic/claude-sonnet-4.5:beta", "claude-sonnet-4-5", "sonnet", 4, 5, false},
		{"gpt-5-nano", "gpt-5-nano", "", 0, 0, true},
		{"openai/gpt-5.1", "gpt-5.1", "", 0, 0, true},
		{"o4-mini", "o4-mini", "", 0, 0, true},
		{"gpt-4.1-nano", "gpt-4.1-nano", "", 0, 0, false},
		{"gpt-4o-mini", "gpt-4o-mini", "", 0, 0, false},
		{"llama-3.3-70b-versatile", "llama-3.3-70b-versatile", "", 0, 0, false},
	}
	for _, c := range cases {
		f := ModelFamily(c.in)
		if f.ID != c.id || f.Tier != c.tier || f.Major != c.major || f.Minor != c.minor || f.OpenAIReasoning != c.reasoning {
			t.Errorf("%s: got %+v", c.in, f)
		}
	}
}

func TestApplyModelCompatSampling(t *testing.T) {
	cases := []struct {
		model string
		drop  bool
	}{
		// rejected (verified with real calls 2026-12)
		{"claude-haiku-5-5", true}, {"anthropic/claude-haiku-5.5", true}, {"claude-sonnet-5-5", true},
		{"anthropic/claude-sonnet-5.5", true}, {"claude-sonnet-5", true}, {"claude-opus-5-5", true},
		{"claude-opus-5", true}, {"claude-opus-4-8", true}, {"claude-opus-4-7", true}, {"claude-fable-5-2", true},
		{"claude-mythos-5-2", true},
		// accepted
		{"claude-haiku-4-5", false}, {"claude-haiku-4-5-20251001", false}, {"claude-sonnet-4-6", false},
		{"claude-opus-4-6", false}, {"claude-3-5-sonnet-20241022", false}, {"gpt-5-nano", false},
		{"llama-3.3-70b", false},
	}
	for _, c := range cases {
		req := &ChatRequest{Model: c.model, Temperature: f64(0.2), TopP: f64(0.9)}
		dropped := ApplyModelCompat(req)
		if c.drop {
			if req.Temperature != nil || req.TopP != nil || !reflect.DeepEqual(dropped, []string{"temperature", "top_p"}) {
				t.Errorf("%s: want temperature/top_p dropped, got %v (temp=%v)", c.model, dropped, req.Temperature)
			}
		} else if req.Temperature == nil || *req.Temperature != 0.2 || req.TopP == nil || len(dropped) != 0 {
			t.Errorf("%s: want kept, got dropped=%v", c.model, dropped)
		}
	}
	// Only parameters actually present are reported.
	req := &ChatRequest{Model: "claude-sonnet-5-5", Temperature: f64(0)}
	if d := ApplyModelCompat(req); !reflect.DeepEqual(d, []string{"temperature"}) {
		t.Fatalf("got %v", d)
	}
	if d := ApplyModelCompat(&ChatRequest{Model: "claude-sonnet-5-5"}); d != nil {
		t.Fatalf("got %v", d)
	}
}

func TestApplyModelCompatStop(t *testing.T) {
	for _, m := range []string{"gpt-5-nano", "openai/gpt-5-mini", "gpt-5", "gpt-5.1", "gpt-5-chat", "o3-mini", "o4-mini"} {
		req := &ChatRequest{Model: m, Stop: []string{"\n"}, Temperature: f64(0.5)}
		if d := ApplyModelCompat(req); !reflect.DeepEqual(d, []string{"stop"}) || req.Stop != nil || req.Temperature == nil {
			t.Errorf("%s: %v", m, d)
		}
	}
	for _, m := range []string{"gpt-4.1-nano", "gpt-4o-mini", "claude-haiku-5-5", "llama-3.3-70b"} {
		req := &ChatRequest{Model: m, Stop: []string{"\n"}}
		if d := ApplyModelCompat(req); len(d) != 0 || len(req.Stop) != 1 {
			t.Errorf("%s: %v", m, d)
		}
	}
}

func decodeJSON(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func mustJSONString(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// inbox0's triage schema: the request that failed in production.
const inboxSchema = `{
  "type": "object",
  "properties": {
    "label": {"type": "string", "enum": ["urgent", "later"]},
    "confidence": {"type": "number", "minimum": 0, "maximum": 1, "description": "How sure."},
    "reason": {"type": "string", "maxLength": 300}
  },
  "required": ["label", "confidence", "reason"],
  "additionalProperties": false
}`

func TestClaudeSchemaInbox(t *testing.T) {
	in := decodeJSON(t, inboxSchema)
	before := mustJSONString(t, in)
	out := ClaudeSchema(in)
	if mustJSONString(t, in) != before {
		t.Fatal("input schema was modified")
	}
	want := decodeJSON(t, `{
  "type": "object",
  "properties": {
    "label": {"type": "string", "enum": ["urgent", "later"]},
    "confidence": {"type": "number", "description": "How sure. (maximum: 1, minimum: 0)"},
    "reason": {"type": "string", "maxLength": 300}
  },
  "required": ["label", "confidence", "reason"],
  "additionalProperties": false
}`)
	if !reflect.DeepEqual(out, want) {
		t.Fatalf("got %s", mustJSONString(t, out))
	}
	if again := ClaudeSchema(out); !reflect.DeepEqual(again, out) {
		t.Fatalf("not idempotent: %s", mustJSONString(t, again))
	}
}

func TestClaudeSchemaNested(t *testing.T) {
	in := decodeJSON(t, `{
  "type": "object",
  "properties": {
    "minimum": {"type": "integer", "minimum": 1, "multipleOf": 2},
    "maximum": {"type": "string", "format": "phone"},
    "description": {"type": "string", "format": "email"},
    "items": {"type": "array", "items": {"$ref": "#/$defs/Item"}, "minItems": 2, "maxItems": 5, "uniqueItems": true},
    "one": {"type": "array", "items": {"type": "string"}, "minItems": 1},
    "choice": {"oneOf": [{"type": "number", "exclusiveMinimum": 0}, {"type": "null"}]},
    "free": {"type": "object", "additionalProperties": {"type": "string"}},
    "loose": {"type": "object", "properties": {"a": {"type": "string"}}, "minProperties": 1}
  },
  "required": ["minimum"],
  "$defs": {
    "Item": {"type": "object", "properties": {"score": {"type": "number", "exclusiveMaximum": 10}}, "required": ["score"]},
    "maximum": {"type": "number", "maximum": 3}
  }
}`)
	out := ClaudeSchema(in)
	got := mustJSONString(t, out)
	want := mustJSONString(t, decodeJSON(t, `{
  "type": "object",
  "properties": {
    "minimum": {"type": "integer", "description": "(minimum: 1, multipleOf: 2)"},
    "maximum": {"type": "string", "description": "(format: phone)"},
    "description": {"type": "string", "format": "email"},
    "items": {"type": "array", "items": {"$ref": "#/$defs/Item"}, "description": "(maxItems: 5, minItems: 2, uniqueItems: true)"},
    "one": {"type": "array", "items": {"type": "string"}, "minItems": 1},
    "choice": {"anyOf": [{"type": "number", "description": "(exclusiveMinimum: 0)"}, {"type": "null"}]},
    "free": {"type": "object", "additionalProperties": false, "description": "(additional properties: {\"type\":\"string\"})"},
    "loose": {"type": "object", "properties": {"a": {"type": "string"}}, "additionalProperties": false, "description": "(minProperties: 1)"}
  },
  "required": ["minimum"],
  "additionalProperties": false,
  "$defs": {
    "Item": {"type": "object", "properties": {"score": {"type": "number", "description": "(exclusiveMaximum: 10)"}}, "required": ["score"], "additionalProperties": false},
    "maximum": {"type": "number", "description": "(maximum: 3)"}
  }
}`))
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if again := mustJSONString(t, ClaudeSchema(out)); again != got {
		t.Fatalf("not idempotent: %s", again)
	}
}

func TestClaudeResponseFormat(t *testing.T) {
	rf := map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "triage", "strict": true, "schema": decodeJSON(t, inboxSchema)}}
	before := mustJSONString(t, rf)
	req := &ChatRequest{Model: "anthropic/claude-haiku-5.5", ResponseFormat: rf}
	ApplyModelCompat(req)
	if mustJSONString(t, rf) != before {
		t.Fatal("caller's response_format was modified")
	}
	got := mustJSONString(t, req.ResponseFormat)
	if strings.Contains(got, `"minimum"`) || !strings.Contains(got, `"name":"triage"`) || !strings.Contains(got, `(maximum: 1, minimum: 0)`) {
		t.Fatalf("got %s", got)
	}
	// Non-Claude models keep the schema untouched; json_object passes through.
	req = &ChatRequest{Model: "gpt-4o-mini", ResponseFormat: rf}
	ApplyModelCompat(req)
	if mustJSONString(t, req.ResponseFormat) != before {
		t.Fatal("non-Claude schema rewritten")
	}
	jo := map[string]any{"type": "json_object"}
	if !reflect.DeepEqual(ClaudeResponseFormat(jo), jo) {
		t.Fatal("json_object changed")
	}
}

func TestSanitizeErrorMessage(t *testing.T) {
	cases := map[string]string{
		"`temperature` is deprecated for this model.":                          "`temperature` is deprecated for this model.",
		"invalid x-api-key sk-ant-api03-abcdefghijklmnop_QRST":                 "invalid x-api-key [redacted]",
		"Incorrect API key provided: rsk_live_1234567890abcdef.":               "Incorrect API key provided: [redacted].",
		"Authorization: Bearer eyJhbGciOi.eyJzdWIiOiIx.sig failed":             "Authorization: [redacted] failed",
		"API key not valid. key=AIzaSyA1234567890abcdefghijklmnop":             "API key not valid. key=[redacted]",
		"token: abcdef123456 rejected":                                         "token: [redacted] rejected",
		"request req_011CXabc failed":                                          "request req_011CXabc failed",
		"bad id 9f8e7d6c5b4a39281706f5e4d3c2b1a0ffeeddccbbaa":                  "bad id [redacted]",
		"output_config.format.schema: For 'number' type, property 'minimum' …": "output_config.format.schema: For 'number' type, property 'minimum' …",
		"  multi\n\nline\tmessage ":                                            "multi line message",
	}
	for in, want := range cases {
		if got := SanitizeErrorMessage(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
	long := SanitizeErrorMessage(strings.Repeat("é", 400))
	if len(long) > MaxStoredErrorMessage || !strings.HasSuffix(long, "…") || !json.Valid([]byte(mustJSONString(t, long))) {
		t.Fatalf("long: %d %q", len(long), long[len(long)-10:])
	}
}

func TestClaudeSchemaPrefixItems(t *testing.T) {
	in := map[string]any{
		"type": "array",
		"prefixItems": []any{
			map[string]any{"type": "string"},
			map[string]any{"type": "number", "minimum": 0},
		},
	}
	out := ClaudeSchema(in)
	if _, ok := out["prefixItems"]; ok {
		t.Fatalf("prefixItems must be removed: %v", out)
	}
	items, _ := out["items"].(map[string]any)
	branches, _ := items["anyOf"].([]any)
	if len(branches) != 2 {
		t.Fatalf("items.anyOf should hold the 2 positional schemas: %v", out)
	}
	if b, _ := branches[1].(map[string]any); b["minimum"] != nil {
		t.Errorf("positional schemas must be rewritten too: %v", b)
	}
	if d, _ := out["description"].(string); !strings.Contains(d, "prefixItems") {
		t.Errorf("order must be noted in the description: %q", d)
	}
	if _, ok := in["prefixItems"]; !ok {
		t.Error("input must not be modified")
	}
	again := ClaudeSchema(out)
	if !reflect.DeepEqual(again, out) {
		t.Errorf("rewrite must be idempotent:\n%v\n%v", out, again)
	}
}

func TestClaudeJSONObject(t *testing.T) {
	jo := map[string]any{"type": "json_object"}
	cases := []struct {
		model string
		rf    any
		want  bool
	}{
		{"anthropic/claude-haiku-5.5", jo, true},
		{"claude-sonnet-5-5", jo, true},
		{"anthropic/claude-haiku-5.5", map[string]any{"type": "json_schema", "json_schema": map[string]any{"schema": map[string]any{}}}, false},
		{"anthropic/claude-haiku-5.5", nil, false},
		{"openai/gpt-4o-mini", jo, false},
	}
	for _, c := range cases {
		if got := claudeJSONObject(&ChatRequest{Model: c.model, ResponseFormat: c.rf}); got != c.want {
			t.Errorf("%s %v: got %v want %v", c.model, c.rf, got, c.want)
		}
	}
}

func TestForcedToolChoice(t *testing.T) {
	for _, tc := range []struct {
		model string
		in    any
		want  any
	}{
		{"claude-sonnet-5-5", "required", "auto"},
		{"anthropic/claude-sonnet-5.5", map[string]any{"type": "function", "function": map[string]any{"name": "f"}}, "auto"},
		{"claude-sonnet-5-5", "auto", "auto"},
		{"claude-sonnet-5-5", "none", "none"},
		{"claude-sonnet-5", "required", "required"},
		{"claude-opus-4-7", "required", "required"},
		{"gpt-5", "required", "required"},
	} {
		req := &ChatRequest{Model: tc.model, ToolChoice: tc.in}
		dropped := ApplyModelCompat(req)
		if req.ToolChoice != tc.want {
			t.Errorf("%s %v: got %v", tc.model, tc.in, req.ToolChoice)
		}
		if (tc.want == "auto" && tc.in != "auto") != slices.Contains(dropped, ParamToolChoice) {
			t.Errorf("%s %v: dropped %v", tc.model, tc.in, dropped)
		}
	}
	rej := &ProviderError{HTTP: 400, Message: `The model returned the following errors: tool_choice: type "tool" and "any" are not supported for this model.`}
	if !IsForcedToolChoiceRejection(rej) {
		t.Error("Mesh rejection not recognised")
	}
	if IsForcedToolChoiceRejection(&ProviderError{HTTP: 400, Message: "max_tokens: field required"}) ||
		IsForcedToolChoiceRejection(&ProviderError{HTTP: 500, Message: rej.Message}) {
		t.Error("false positive")
	}
}
