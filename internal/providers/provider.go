package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ToolFunction describes a callable function in a tool definition.
type ToolFunction struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

// Tool is a tool definition passed to the model.
type Tool struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

// ToolCallFunction holds the function name and arguments for a tool call.
type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolCall represents a single tool invocation in an assistant message.
type ToolCall struct {
	Index    *int             `json:"index,omitempty"` // streaming deltas: position of the tool call
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function ToolCallFunction `json:"function"`
}

// ImageURL is the OpenAI image_url object of an image content part. URL is a
// "data:image/<type>;base64,<data>" URL or an http(s) URL. Detail ("auto",
// "low", "high") is forwarded to OpenAI-compatible providers as-is.
type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

// ContentPart is one OpenAI content part: {"type":"text","text":…} or
// {"type":"image_url","image_url":{…}}.
type ContentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

// ChatMessage is a single message in the conversation.
// Content is a string for text-only messages; ToolCalls is populated for
// assistant messages that invoke tools; ToolCallID identifies tool-result messages.
//
// Parts is set only when a (user) message carries at least one image: it holds
// the message's text and image parts in the caller's order, and Content still
// holds the message's text parts joined with "\n". Text-only messages never set
// Parts, so their wire format is the plain string it always was. Parts is never
// decoded from provider responses.
type ChatMessage struct {
	Role       string        `json:"role"`
	Content    string        `json:"content,omitempty"`
	ToolCalls  []ToolCall    `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	Name       string        `json:"name,omitempty"`
	Parts      []ContentPart `json:"-"`
}

// MarshalJSON writes the OpenAI wire form: content is the Parts array when the
// message has parts, else the plain string (omitted when empty, as before).
func (m ChatMessage) MarshalJSON() ([]byte, error) {
	type plain ChatMessage
	if len(m.Parts) == 0 {
		return json.Marshal(plain(m))
	}
	return json.Marshal(struct {
		plain
		Content []ContentPart `json:"content"`
	}{plain(m), m.Parts})
}

// ChatRequest is the unified request format passed to providers.
type ChatRequest struct {
	Model       string        `json:"model"`
	Messages    []ChatMessage `json:"messages"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
	Temperature *float64      `json:"temperature,omitempty"` // pointer so that 0 is forwarded
	TopP        *float64      `json:"top_p,omitempty"`
	Seed        *int          `json:"seed,omitempty"`
	User        string        `json:"user,omitempty"`
	Stream      bool          `json:"stream,omitempty"`
	Stop        []string      `json:"stop,omitempty"`
	Tools       []Tool        `json:"tools,omitempty"`
	ToolChoice  any           `json:"tool_choice,omitempty"`
	// ResponseFormat is forwarded as-is (e.g. {"type":"json_object"}).
	ResponseFormat any `json:"response_format,omitempty"`
}

// Usage contains token counts.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	// Cost is the request's cost in USD as reported by the provider (usage.cost
	// or a top-level cost field); 0 = not reported. Never sent to clients.
	Cost float64 `json:"-"`
}

// RateLimitHeaders holds rate limit information parsed from provider response headers.
type RateLimitHeaders struct {
	LimitRPM     int
	RemainingRPM int
	LimitTPM     int
	RemainingTPM int
	LimitTPD     int
	RemainingTPD int
	ResetAt      string
}

// ChatResponse is a non-streaming response.
type ChatResponse struct {
	ID           string            `json:"id"`
	Model        string            `json:"model"`
	Content      string            `json:"content"`
	ToolCalls    []ToolCall        `json:"tool_calls,omitempty"`
	FinishReason string            `json:"finish_reason,omitempty"`
	Usage        Usage             `json:"usage"`
	Cost         float64           `json:"cost,omitempty"` // provider-reported USD cost (usage.cost or cost); 0 = not reported
	RateLimit    *RateLimitHeaders `json:"-"`
}

// ChatChunk is a single streaming chunk.
type ChatChunk struct {
	ID           string     `json:"id"`
	Model        string     `json:"model"`
	Content      string     `json:"content"`
	ToolCalls    []ToolCall `json:"tool_calls,omitempty"`
	FinishReason string     `json:"finish_reason,omitempty"`
	Done         bool       `json:"done"`
	// Usage is set on the final usage-only chunk (stream_options.include_usage).
	Usage *Usage `json:"usage,omitempty"`
	// Cost is a chunk-level provider-reported cost in USD (Mesh API streams
	// `cost` on its chunks); 0 = none.
	Cost float64 `json:"-"`
	// Err is set when the stream failed after it started (SSE error event,
	// premature EOF, read error). No further chunks follow an Err chunk.
	Err *ProviderError `json:"-"`
	// Raw SSE line for passthrough
	Raw string `json:"raw,omitempty"`
}

// HealthResult is the result of a 1-token health probe.
type HealthResult struct {
	OK        bool
	LatencyMs int64
	Error     string
	RateLimit *RateLimitHeaders // observed from probe response headers
}

// ErrorClass classifies provider errors for routing decisions.
type ErrorClass string

const (
	ErrorClassRateLimit          ErrorClass = "rate_limit"
	ErrorClassInsufficientCredit ErrorClass = "insufficient_credits"
	ErrorClassAuth               ErrorClass = "auth"
	ErrorClassModelUnavailable   ErrorClass = "model_unavailable"
	ErrorClassBadRequest         ErrorClass = "bad_request"
	ErrorClassTransient          ErrorClass = "transient"
)

// ProviderError is a classified provider failure.
//
// Message is the provider's own error message (<= 1000 chars): it may be
// returned to the caller for a bad_request, and is persisted in the request log
// only after SanitizeErrorMessage (secrets redacted, <= 500 bytes); it is never
// logged. Code is the provider's structured error code/type (<= 200 chars).
// Error() deliberately omits Message.
type ProviderError struct {
	Class      ErrorClass
	HTTP       int
	Code       string
	RetryAfter time.Duration
	Message    string
}

func (e *ProviderError) Error() string {
	return fmt.Sprintf("provider error [%s] code=%q (http %d)", e.Class, e.Code, e.HTTP)
}

// Classifier is optionally implemented by adapters with provider-specific rules.
// body is at most 64 KiB of the response.
type Classifier interface {
	Classify(status int, h http.Header, body []byte) *ProviderError
}

// ModelInfo describes a model discovered from a provider's API.
type ModelInfo struct {
	ID                string
	DisplayName       string
	ContextWindow     int
	MaxOutputTokens   int
	InputCostPerMTok  float64 // USD per million input tokens
	OutputCostPerMTok float64 // USD per million output tokens
	SupportsStreaming bool
	ParameterCountB   float64 // total parameters in billions (0 = unknown)
	Architecture      string  // e.g. "dense", "MoE", "SSM"
	// Caps are the chat capabilities the provider's listing declares for the
	// model; a nil field means the listing does not say (unknown).
	Caps  ModelCaps
	Extra map[string]any
}

// ModelCaps holds tri-state capability flags: nil = unknown, else yes/no.
type ModelCaps struct {
	Vision *bool // accepts image input
	Tools  *bool // supports tool / function calling
	JSON   *bool // supports response_format json_object / json_schema
}

// Bool returns a pointer to b (for ModelCaps literals).
func Bool(b bool) *bool { return &b }

// capsFromLists derives capability flags from OpenAI-style listing metadata:
// input modalities (vision) and supported request parameters (tools, json).
// A nil list leaves the matching flags unknown.
func capsFromLists(inputModalities, supportedParams []string) ModelCaps {
	var c ModelCaps
	if inputModalities != nil {
		c.Vision = Bool(containsFold(inputModalities, "image"))
	}
	if supportedParams != nil {
		c.Tools = Bool(containsFold(supportedParams, "tools") || containsFold(supportedParams, "functions"))
		c.JSON = Bool(containsFold(supportedParams, "response_format") || containsFold(supportedParams, "structured_outputs"))
	}
	return c
}

func containsFold(list []string, v string) bool {
	for _, s := range list {
		if strings.EqualFold(strings.TrimSpace(s), v) {
			return true
		}
	}
	return false
}

// Provider is the interface every provider adapter must implement.
type Provider interface {
	Name() string
	// Complete performs a non-streaming completion.
	Complete(ctx context.Context, req *ChatRequest, apiKey string) (*ChatResponse, error)
	// Stream performs a streaming completion; returns a channel of chunks.
	Stream(ctx context.Context, req *ChatRequest, apiKey string) (<-chan ChatChunk, error)
	// HealthCheck performs a minimal-token probe.
	HealthCheck(ctx context.Context, apiKey string) (*HealthResult, error)
	// DefaultModels returns the default models for this provider (used before discovery).
	DefaultModels() []string
	// ListModels queries the provider's API to discover available models and their metadata.
	ListModels(ctx context.Context, apiKey string) ([]ModelInfo, error)
}
