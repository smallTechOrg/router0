package providers

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Model compatibility rules: request parameters some model families reject
// (400) are dropped or rewritten before the request reaches the provider, so a
// caller's request does not fail on a parameter the serving model no longer
// accepts. Rules key on the model family (the provider model id normalised by
// ModelFamily), so they hold whichever provider serves the model (Mesh API,
// Anthropic, OpenRouter, ...). To support another model family, add a rule to
// modelRules.

// Request parameters a rule can drop (also the names reported in the
// X-Router0-Dropped-Params response header).
const (
	ParamTemperature = "temperature"
	ParamTopP        = "top_p"
	ParamStop        = "stop"
	// ParamToolChoice is reported when a forced tool_choice ("required" or a
	// named function) is relaxed to "auto"; the tools themselves are kept.
	ParamToolChoice = "tool_choice"
)

// ModelRule describes how requests to one model family are adapted.
type ModelRule struct {
	Name  string
	Match func(f Family) bool
	// Drop lists request parameters the family rejects; they are removed.
	Drop []string
	// ClaudeSchema rewrites a json_schema response_format for Claude structured
	// outputs (see ClaudeSchema).
	ClaudeSchema bool
	// NoForcedToolChoice relaxes a forced tool_choice to "auto" (see
	// RelaxForcedToolChoice).
	NoForcedToolChoice bool
}

var modelRules = []ModelRule{
	{
		// Verified 2026-12 against Anthropic and Mesh API: Claude Opus 4.7+,
		// Sonnet 5+, Haiku 5+ and every Fable / Mythos model answer 400
		// "`temperature` is deprecated for this model" (same for top_p; Sonnet
		// 5.5 / Haiku 5.5 accept only the default value). Opus 4.6, Sonnet 4.6
		// and Haiku 4.5 still accept both.
		Name: "claude-no-sampling",
		Match: func(f Family) bool {
			if !f.Claude {
				return false
			}
			switch f.Tier {
			case "fable", "mythos":
				return true
			case "opus":
				return f.AtLeast(4, 7)
			case "sonnet", "haiku":
				return f.AtLeast(5, 0)
			}
			return f.AtLeast(5, 0) // a future tier: same as the current generation
		},
		Drop: []string{ParamTemperature, ParamTopP},
	},
	{
		// Claude structured outputs reject numeric bounds, most array/object
		// limits and other keywords (400 "output_config.format.schema: ...").
		Name:         "claude-structured-outputs",
		Match:        func(f Family) bool { return f.Claude },
		ClaudeSchema: true,
	},
	{
		// Verified 2026-12 (router0 request logs, Anthropic and Mesh API):
		// Claude Sonnet 5.5 answers 400 "tool_choice: type "tool" and "any" are
		// not supported for this model". Models not listed here that reject it
		// are handled by a one-time retry (IsForcedToolChoiceRejection).
		Name:               "claude-no-forced-tool-choice",
		Match:              func(f Family) bool { return f.Claude && f.Tier == "sonnet" && f.AtLeast(5, 5) },
		NoForcedToolChoice: true,
	},
	{
		// OpenAI reasoning models (GPT-5 family, o-series): "Unsupported
		// parameter: 'stop' is not supported with this model." (verified via
		// Mesh API for gpt-5, gpt-5-mini, gpt-5-nano, gpt-5.1, gpt-5-chat).
		Name:  "openai-reasoning-no-stop",
		Match: func(f Family) bool { return f.OpenAIReasoning },
		Drop:  []string{ParamStop},
	},
}

// Family is a parsed model id.
type Family struct {
	ID              string // normalised id, e.g. "claude-sonnet-5-5"
	Claude          bool
	Tier            string // claude tier: opus | sonnet | haiku | fable | mythos | ...
	Major, Minor    int    // claude version (0 when unknown)
	OpenAIReasoning bool
}

// AtLeast reports whether the Claude version is >= major.minor.
func (f Family) AtLeast(major, minor int) bool {
	return f.Major > major || (f.Major == major && f.Minor >= minor)
}

var (
	familyDateRe = regexp.MustCompile(`-(\d{8}|\d{4}-\d{2}-\d{2})$`)
	// claude-<tier>-<major>[-<minor>]  (current naming, e.g. claude-opus-4-7)
	claudeNewRe = regexp.MustCompile(`^claude-([a-z]+)-(\d+)(?:-(\d{1,2}))?(?:-|$)`)
	// claude-<major>[-<minor>]-<tier>  (legacy naming, e.g. claude-3-5-sonnet)
	claudeOldRe = regexp.MustCompile(`^claude-(\d+)(?:-(\d{1,2}))?-([a-z]+)`)
	// claude-<tier> with no version (e.g. claude-fable)
	claudeBareRe       = regexp.MustCompile(`^claude-([a-z]+)$`)
	openAIReasoningRe  = regexp.MustCompile(`^(gpt-5|o[134])([-.]|$)`)
	familyVariantSufRe = regexp.MustCompile(`:[a-z0-9._-]+$`)
)

// ModelFamily normalises a provider model id ("anthropic/claude-haiku-5.5",
// "claude-haiku-4-5-20251001", "us.anthropic.claude-opus-4-7", "gpt-5-nano")
// and parses its family.
func ModelFamily(modelID string) Family {
	s := strings.ToLower(strings.TrimSpace(modelID))
	s = familyVariantSufRe.ReplaceAllString(s, "")
	if i := strings.LastIndex(s, "/"); i >= 0 {
		s = s[i+1:]
	}
	if i := strings.Index(s, "claude-"); i > 0 { // bedrock-style "us.anthropic.claude-..."
		s = s[i:]
	}
	s = strings.TrimSuffix(s, "-latest")
	s = familyDateRe.ReplaceAllString(s, "")
	f := Family{ID: s}
	if strings.HasPrefix(s, "claude-") {
		s = strings.ReplaceAll(s, ".", "-")
		f.ID, f.Claude = s, true
		if m := claudeNewRe.FindStringSubmatch(s); m != nil {
			f.Tier, f.Major, f.Minor = m[1], atoiSafe(m[2]), atoiSafe(m[3])
		} else if m := claudeOldRe.FindStringSubmatch(s); m != nil {
			f.Major, f.Minor, f.Tier = atoiSafe(m[1]), atoiSafe(m[2]), m[3]
		} else if m := claudeBareRe.FindStringSubmatch(s); m != nil {
			f.Tier = m[1]
		}
		return f
	}
	f.OpenAIReasoning = openAIReasoningRe.MatchString(s)
	return f
}

func atoiSafe(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// RulesFor returns the rules matching a provider model id.
func RulesFor(modelID string) []ModelRule {
	f := ModelFamily(modelID)
	var out []ModelRule
	for _, r := range modelRules {
		if r.Match(f) {
			out = append(out, r)
		}
	}
	return out
}

// ApplyModelCompat adapts req (already carrying the provider model id in
// req.Model) to the target model: parameters the model rejects are removed
// and a json_schema response_format is rewritten for Claude. It never mutates
// data shared with other attempts (slices/maps are replaced, not edited).
// It returns the names of the parameters it dropped (sorted, de-duplicated).
func ApplyModelCompat(req *ChatRequest) (dropped []string) {
	seen := map[string]bool{}
	for _, r := range RulesFor(req.Model) {
		for _, p := range r.Drop {
			if dropParam(req, p) && !seen[p] {
				seen[p] = true
				dropped = append(dropped, p)
			}
		}
		if r.ClaudeSchema {
			req.ResponseFormat = ClaudeResponseFormat(req.ResponseFormat)
		}
		if r.NoForcedToolChoice && RelaxForcedToolChoice(req) && !seen[ParamToolChoice] {
			seen[ParamToolChoice] = true
			dropped = append(dropped, ParamToolChoice)
		}
	}
	sort.Strings(dropped)
	return dropped
}

func dropParam(req *ChatRequest, p string) bool {
	switch p {
	case ParamTemperature:
		if req.Temperature != nil {
			req.Temperature = nil
			return true
		}
	case ParamTopP:
		if req.TopP != nil {
			req.TopP = nil
			return true
		}
	case ParamStop:
		if len(req.Stop) > 0 {
			req.Stop = nil
			return true
		}
	}
	return false
}

// isForcedToolChoice reports whether an OpenAI-style tool_choice forces tool
// use: "required" (or Anthropic's "any"), or an object naming a function/tool.
func isForcedToolChoice(tc any) bool {
	switch v := tc.(type) {
	case string:
		return v == "required" || v == "any"
	case map[string]any:
		t, _ := v["type"].(string)
		return t == "function" || t == "tool" || t == "required" || t == "any"
	}
	return false
}

// RelaxForcedToolChoice replaces a forced tool_choice with "auto" and reports
// whether it did. The model still sees the tools and usually calls the one the
// prompt asks for, but it may also answer in text.
func RelaxForcedToolChoice(req *ChatRequest) bool {
	if !isForcedToolChoice(req.ToolChoice) {
		return false
	}
	req.ToolChoice = "auto"
	return true
}

// IsForcedToolChoiceRejection reports whether err is a provider's 400 refusing
// a forced tool_choice for the model (Anthropic and Bedrock via Mesh: "tool_choice:
// type "tool" and "any" are not supported for this model").
func IsForcedToolChoiceRejection(err error) bool {
	pe, ok := err.(*ProviderError)
	if !ok || pe.HTTP != 400 {
		return false
	}
	m := strings.ToLower(pe.Message)
	return strings.Contains(m, "tool_choice") && strings.Contains(m, "not supported")
}

// ---- JSON schema rewrite for Claude structured outputs ----

// claudeMovedKeywords are moved into the schema's description: Claude
// structured outputs reject them (verified 2026-12 via Mesh API -> Claude:
// "For 'number' type, property 'minimum' is not supported", same for the rest).
// minLength / maxLength / pattern / enum / const / allOf / anyOf / $ref and
// the documented string formats are accepted and kept.
var claudeMovedKeywords = []string{
	"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", // numbers
	"maxItems", "uniqueItems", "contains", "minContains", "maxContains", // arrays
	"minProperties", "maxProperties", "patternProperties", "propertyNames", // objects
	"not",
}

// claudeStringFormats are the string formats Claude structured outputs accept;
// any other format is moved into the description.
var claudeStringFormats = map[string]bool{
	"date-time": true, "time": true, "date": true, "duration": true, "email": true, "hostname": true,
	"uri": true, "ipv4": true, "ipv6": true, "uuid": true,
}

// schemaMapKeys hold maps of name -> schema (keys are property/definition
// names, never keywords). schemaListKeys hold arrays of schemas; schemaKeys
// hold a single schema.
var (
	schemaMapKeys  = map[string]bool{"properties": true, "$defs": true, "definitions": true, "dependentSchemas": true}
	schemaListKeys = map[string]bool{"anyOf": true, "allOf": true, "oneOf": true, "prefixItems": true}
	schemaKeys     = map[string]bool{"items": true, "additionalItems": true, "if": true, "then": true, "else": true}
)

// ClaudeResponseFormat returns rf with a json_schema schema rewritten by
// ClaudeSchema (a new value; rf is not modified). Other formats pass through.
func ClaudeResponseFormat(rf any) any {
	m, ok := rf.(map[string]any)
	if !ok || m["type"] != "json_schema" {
		return rf
	}
	js, ok := m["json_schema"].(map[string]any)
	if !ok {
		return rf
	}
	schema, ok := js["schema"].(map[string]any)
	if !ok {
		return rf
	}
	njs := make(map[string]any, len(js))
	for k, v := range js {
		njs[k] = v
	}
	njs["schema"] = ClaudeSchema(schema)
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	out["json_schema"] = njs
	return out
}

// ClaudeSchema returns a copy of a JSON schema that Claude structured outputs
// accept, as Anthropic's SDKs do: unsupported constraints are moved into the
// description (e.g. "(minimum: 0, maximum: 1)") so the model still sees them;
// objects get additionalProperties: false (required); oneOf becomes anyOf;
// minItems above 1 is moved to the description (only 0 and 1 are accepted).
// The result is idempotent: rewriting it again changes nothing.
func ClaudeSchema(schema map[string]any) map[string]any {
	out, _ := claudeNode(schema).(map[string]any)
	return out
}

func claudeNode(node any) any {
	switch n := node.(type) {
	case []any:
		out := make([]any, len(n))
		for i, x := range n {
			out[i] = claudeNode(x)
		}
		return out
	case map[string]any:
		return claudeSchemaObject(n)
	}
	return node
}

func claudeSchemaObject(n map[string]any) map[string]any {
	out := make(map[string]any, len(n))
	var notes []string
	note := func(k string, v any) { notes = append(notes, k+": "+renderJSONish(v)) }
	for k, v := range n {
		switch {
		case schemaMapKeys[k]:
			if mm, ok := v.(map[string]any); ok {
				nm := make(map[string]any, len(mm))
				for name, sub := range mm { // names are kept verbatim, even "minimum"
					nm[name] = claudeNode(sub)
				}
				out[k] = nm
			} else {
				out[k] = v
			}
		case schemaListKeys[k] || schemaKeys[k]:
			out[k] = claudeNode(v)
		case k == "additionalProperties":
			if sub, ok := v.(map[string]any); ok {
				out[k] = claudeNode(sub) // replaced below for objects
			} else {
				out[k] = v
			}
		default:
			out[k] = v
		}
	}
	// prefixItems (tuple schemas) is rejected: each position's schema becomes
	// one branch of items.anyOf and the order is noted in the description.
	if pi, ok := out["prefixItems"].([]any); ok {
		delete(out, "prefixItems")
		if len(pi) > 0 {
			if _, has := out["items"]; !has || out["items"] == false {
				out["items"] = map[string]any{"anyOf": pi}
			}
			notes = append(notes, fmt.Sprintf("prefixItems: item i (0-based, first %d) must match the i-th anyOf branch of items, in order", len(pi)))
		}
	}
	for _, k := range claudeMovedKeywords {
		if v, ok := out[k]; ok {
			note(k, v)
			delete(out, k)
		}
	}
	if f, ok := out["format"].(string); ok && !claudeStringFormats[f] {
		note("format", f)
		delete(out, "format")
	}
	if v, ok := out["minItems"]; ok && !isZeroOrOne(v) {
		note("minItems", v)
		delete(out, "minItems")
	}
	if v, ok := out["oneOf"]; ok {
		if _, has := out["anyOf"]; !has {
			out["anyOf"] = v
			delete(out, "oneOf")
		}
	}
	if isObjectSchema(out) {
		if ap, ok := out["additionalProperties"]; ok && ap != false {
			notes = append(notes, "additional properties: "+renderJSONish(ap))
		}
		out["additionalProperties"] = false
	}
	if len(notes) > 0 {
		sort.Strings(notes)
		desc, _ := out["description"].(string)
		out["description"] = strings.TrimSpace(strings.TrimSpace(desc) + " (" + strings.Join(notes, ", ") + ")")
	}
	return out
}

func isObjectSchema(m map[string]any) bool {
	switch t := m["type"].(type) {
	case string:
		return t == "object"
	case []any:
		for _, x := range t {
			if x == "object" {
				return true
			}
		}
		return false
	}
	_, hasProps := m["properties"]
	return hasProps
}

// renderJSONish renders a keyword value for a description: numbers and strings
// plainly, anything else as compact JSON-like text.
func renderJSONish(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	}
	if b, err := json.Marshal(v); err == nil {
		return string(b)
	}
	return fmt.Sprint(v)
}

func isZeroOrOne(v any) bool {
	switch x := v.(type) {
	case float64:
		return x == 0 || x == 1
	case int:
		return x == 0 || x == 1
	case int64:
		return x == 0 || x == 1
	}
	return false
}

// claudeJSONObject reports whether req asks a Claude model for json_object
// output. That mode is instruction-only (not enforced), and Claude often wraps
// the reply in a ```json fence, so callers strip it (see stripJSONFences).
func claudeJSONObject(req *ChatRequest) bool {
	rf, err := parseResponseFormat(req.ResponseFormat)
	if err != nil || rf.Type != "json_object" {
		return false
	}
	for _, r := range RulesFor(req.Model) {
		if r.ClaudeSchema {
			return true
		}
	}
	return false
}
