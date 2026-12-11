package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/zer0-router/zer0/internal/auth"
	"github.com/zer0-router/zer0/internal/catalog"
	"github.com/zer0-router/zer0/internal/keys"
	"github.com/zer0-router/zer0/internal/metadata"
	"github.com/zer0-router/zer0/internal/metrics"
	"github.com/zer0-router/zer0/internal/pricing"
	"github.com/zer0-router/zer0/internal/providers"
	"github.com/zer0-router/zer0/internal/routing"
	"github.com/zer0-router/zer0/internal/tokens"
)

const (
	// maxRequestBody caps the JSON body. 20 MiB fits ~14 MiB of images after
	// base64 (a few typical images; Anthropic caps each image at 5 MB and a
	// request at 32 MB) while staying under Cloud Run's 32 MiB request limit.
	maxRequestBody   = 20 << 20
	providersHeader  = "X-Router0-Providers"
	statusClientGone = 499 // logged only; nothing is written to a departed client
)

// ProviderOrderer is satisfied by *keys.PriorityStore.
type ProviderOrderer interface {
	ProviderOrder(ctx context.Context, orgID string) ([]string, error)
}

// ActiveKeyLister is satisfied by *keys.Repository.
type ActiveKeyLister interface {
	ActiveByOrgProvider(ctx context.Context, orgID, provider string) ([]*keys.ProviderKey, error)
}

// InferenceConfig holds the explicit dependencies of the inference handler.
type InferenceConfig struct {
	Resolver catalog.Resolver // *catalog.CatalogResolver
	Priority ProviderOrderer  // *keys.PriorityStore
	Keys     ActiveKeyLister  // *keys.Repository
	Executor *routing.Executor
	Recorder *metadata.Recorder // optional (nil = no request log)
	// FirstByteTimeout: streaming time allowed until the first upstream chunk.
	// Zero reads ROUTER0_STREAM_FIRST_BYTE_TIMEOUT_SECONDS (20).
	FirstByteTimeout time.Duration
	// Decrypt turns a stored key into plaintext; nil uses keys.Decrypt.
	Decrypt func(*keys.ProviderKey) (string, error)
	// Pricing is the catalog price fallback for cost estimates (catalog.Repository);
	// optional. Used when the provider reports no cost and the static table has none.
	Pricing Pricer
	// TokenBudgets enforces per-service-token monthly budgets (tokens.BudgetGuard);
	// optional (nil = no token budgets).
	TokenBudgets TokenBudgetChecker
	// Aliases looks up multi-step aliases (catalog.Repository); optional. When
	// set, a requested name that is an alias is routed through its steps, and
	// plain names are resolved without the resolver's own alias step.
	Aliases AliasSource
}

// AliasSource returns an org alias with its steps, or nil if name is not one.
type AliasSource interface {
	Alias(ctx context.Context, orgID, name string) (*catalog.Alias, error)
}

// modelResolver is implemented by *catalog.CatalogResolver: Resolve without
// the alias step, for a kind (chat or embedding).
type modelResolver interface {
	ResolveModelKind(ctx context.Context, orgID, requested, kind string) ([]catalog.Entry, error)
}

// kindResolver is implemented by *catalog.CatalogResolver: Resolve (with the
// resolver's own alias step) for a kind.
type kindResolver interface {
	ResolveKind(ctx context.Context, orgID, requested, kind string) ([]catalog.Entry, error)
}

// otherKindChecker is implemented by *catalog.CatalogResolver: whether a name
// is a model of another kind (for a clearer model_not_found message).
type otherKindChecker interface {
	OtherKind(ctx context.Context, orgID, requested, kind string) (bool, error)
}

// TokenBudgetChecker returns a service token's policy: its budget position
// this month and its model allowlist (tokens.BudgetGuard).
type TokenBudgetChecker interface {
	Policy(ctx context.Context, tokenID string) tokens.Policy
}

// Pricer returns USD-per-million-token prices for an org's provider model.
type Pricer interface {
	Pricing(ctx context.Context, orgID, provider, providerModelID string) (in, out float64, ok bool)
}

// InferenceHandler serves POST /v1/chat/completions.
type InferenceHandler struct {
	resolver catalog.Resolver
	priority ProviderOrderer
	keys     ActiveKeyLister
	exec     *routing.Executor
	streamEx *routing.Executor
	recorder *metadata.Recorder
	firstB   time.Duration
	decrypt  func(*keys.ProviderKey) (string, error)
	pricing  Pricer
	budgets  TokenBudgetChecker
	aliases  AliasSource
}

// NewInferenceHandler wires the handler. The executor's per-attempt timeout
// applies to non-streaming calls; streaming uses a copy without it and enforces
// the first-byte timeout itself.
func NewInferenceHandler(cfg InferenceConfig) *InferenceHandler {
	fb := cfg.FirstByteTimeout
	if fb <= 0 {
		fb = 20 * time.Second
		if v, err := strconv.Atoi(os.Getenv("ROUTER0_STREAM_FIRST_BYTE_TIMEOUT_SECONDS")); err == nil && v > 0 {
			fb = time.Duration(v) * time.Second
		}
	}
	dec := cfg.Decrypt
	if dec == nil {
		dec = func(k *keys.ProviderKey) (string, error) { return keys.Decrypt(k.Ciphertext, k.Nonce) }
	}
	return &InferenceHandler{
		resolver: cfg.Resolver, priority: cfg.Priority, keys: cfg.Keys,
		exec: cfg.Executor, streamEx: cfg.Executor.WithAttemptTimeout(0),
		recorder: cfg.Recorder, firstB: fb, decrypt: dec, pricing: cfg.Pricing, budgets: cfg.TokenBudgets,
		aliases: cfg.Aliases,
	}
}

// ---- request parsing ----

type inMessage struct {
	Role       string               `json:"role"`
	Content    json.RawMessage      `json:"content"`
	ToolCalls  []providers.ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string               `json:"tool_call_id,omitempty"`
	Name       string               `json:"name,omitempty"`
}

type chatRequest struct {
	Model               string          `json:"model"`
	Messages            []inMessage     `json:"messages"`
	MaxTokens           int             `json:"max_tokens"`
	MaxCompletionTokens int             `json:"max_completion_tokens"`
	Temperature         *float64        `json:"temperature"`
	TopP                *float64        `json:"top_p"`
	Stop                json.RawMessage `json:"stop"`
	Stream              bool            `json:"stream"`
	StreamOptions       *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	Tools          []providers.Tool `json:"tools"`
	ToolChoice     any              `json:"tool_choice"`
	ResponseFormat any              `json:"response_format"`
	Functions      json.RawMessage  `json:"functions"` // legacy OpenAI field; only read for capability needs
	Seed           *int             `json:"seed"`
	User           string           `json:"user"`
}

// contentError is a 400 for message content that router0 rejects before routing.
type contentError struct{ code, msg string }

func (e *contentError) Error() string { return e.msg }

var (
	errUnsupportedContent = &contentError{"unsupported_content", "Content parts must be of type text or image_url"}
	errImageRole          = &contentError{"unsupported_content", "Image parts are only supported in user messages"}
	errInvalidImage       = &contentError{"invalid_image", "image_url.url must be a data:image/<type>;base64,<data> URL or an http(s) URL"}
)

// inPart is one OpenAI content part as received.
type inPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL *struct {
		URL    string `json:"url"`
		Detail string `json:"detail"`
	} `json:"image_url"`
}

// validImageURL accepts data:image/<type>;base64,<data> and http(s) URLs.
// The base64 payload itself is not decoded here: the provider validates it.
func validImageURL(u string) bool {
	if rest, ok := strings.CutPrefix(u, "data:"); ok {
		meta, data, ok := strings.Cut(rest, ",")
		mt, isB64 := strings.CutSuffix(meta, ";base64")
		return ok && isB64 && data != "" && strings.HasPrefix(strings.ToLower(mt), "image/") && len(mt) > len("image/")
	}
	pu, err := url.Parse(u)
	return err == nil && (pu.Scheme == "http" || pu.Scheme == "https") && pu.Host != ""
}

// parseContent turns a string or an array of content parts into the message
// text (text parts joined with "\n", as before) and, only when the array holds
// an image, the ordered parts. Text-only content never yields parts, so text
// requests reach providers exactly as before.
func parseContent(raw json.RawMessage) (string, []providers.ContentPart, error) {
	t := bytes.TrimSpace(raw) // no copy: content may hold megabytes of base64
	if len(t) == 0 || string(t) == "null" {
		return "", nil, nil
	}
	if t[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", nil, err
		}
		return s, nil, nil
	}
	var in []inPart
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", nil, err
	}
	texts := make([]string, 0, len(in))
	parts := make([]providers.ContentPart, 0, len(in))
	images := 0
	for _, p := range in {
		switch p.Type {
		case "text":
			texts = append(texts, p.Text)
			if p.Text != "" {
				parts = append(parts, providers.ContentPart{Type: "text", Text: p.Text})
			}
		case "image_url":
			if p.ImageURL == nil || !validImageURL(strings.TrimSpace(p.ImageURL.URL)) {
				return "", nil, errInvalidImage
			}
			images++
			parts = append(parts, providers.ContentPart{Type: "image_url",
				ImageURL: &providers.ImageURL{URL: strings.TrimSpace(p.ImageURL.URL), Detail: p.ImageURL.Detail}})
		default:
			return "", nil, errUnsupportedContent
		}
	}
	if images == 0 {
		parts = nil
	}
	return strings.Join(texts, "\n"), parts, nil
}

func parseStop(raw json.RawMessage) []string {
	t := strings.TrimSpace(string(raw))
	if t == "" || t == "null" {
		return nil
	}
	if t[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			return []string{s}
		}
		return nil
	}
	var arr []string
	if json.Unmarshal(raw, &arr) == nil {
		return arr
	}
	return nil
}

func (cr *chatRequest) toProvider() (*providers.ChatRequest, error) {
	msgs := make([]providers.ChatMessage, 0, len(cr.Messages))
	for _, m := range cr.Messages {
		c, parts, err := parseContent(m.Content)
		if err != nil {
			return nil, err
		}
		if len(parts) > 0 && m.Role != "user" {
			return nil, errImageRole
		}
		msgs = append(msgs, providers.ChatMessage{Role: m.Role, Content: c, Parts: parts, ToolCalls: m.ToolCalls, ToolCallID: m.ToolCallID, Name: m.Name})
	}
	mt := cr.MaxTokens
	if mt == 0 {
		mt = cr.MaxCompletionTokens
	}
	return &providers.ChatRequest{
		Messages: msgs, MaxTokens: mt, Temperature: cr.Temperature, TopP: cr.TopP, Seed: cr.Seed,
		User: cr.User, Stream: cr.Stream, Stop: parseStop(cr.Stop), Tools: cr.Tools,
		ToolChoice: cr.ToolChoice, ResponseFormat: cr.ResponseFormat,
	}, nil
}

// ---- per-request state ----

type reqState struct {
	id, orgID, tokenID, requested, canonical string
	tokenName                                string // service token name, for logs (the id is in the request log)
	stream                                   bool
	start                                    time.Time
	alias                                    string        // requested alias ("" = plain model)
	aliasStep                                int           // index of the alias step that served (-1 = none)
	maxAttempts                              int           // attempt limit override (0 = executor default)
	ttft                                     time.Duration // streamed: request start to first upstream chunk (0 = n/a)
	kind                                     string        // catalog.KindChat (default) | catalog.KindEmbedding
}

func (h *InferenceHandler) setBaseHeaders(w http.ResponseWriter, rs *reqState, attempts int) {
	w.Header().Set("X-Router0-Request-Id", rs.id)
	if rs.canonical != "" {
		w.Header().Set("X-Router0-Canonical-Model", rs.canonical)
	}
	w.Header().Set("X-Router0-Attempts", strconv.Itoa(attempts))
	if rs.alias != "" {
		w.Header().Set("X-Router0-Alias", rs.alias)
		if rs.aliasStep >= 0 {
			w.Header().Set("X-Router0-Alias-Step", strconv.Itoa(rs.aliasStep))
		}
	}
}

func (rs *reqState) kindOrChat() string {
	if rs.kind == "" {
		return catalog.KindChat
	}
	return rs.kind
}

// adoptWinner records the serving candidate's alias step and canonical model.
func (rs *reqState) adoptWinner(c *routing.Candidate) {
	if rs.alias == "" || c == nil {
		return
	}
	rs.aliasStep = c.Step
	if c.Canonical != "" {
		rs.canonical = c.Canonical
	}
}

// executor returns base with the request's attempt limit applied.
func (rs *reqState) executor(base *routing.Executor) *routing.Executor {
	if rs.maxAttempts > 0 {
		return base.WithMaxAttempts(rs.maxAttempts)
	}
	return base
}

func toMetaAttempts(in []routing.AttemptRecord, alias bool) []metadata.Attempt {
	out := make([]metadata.Attempt, len(in))
	for i, a := range in {
		out[i] = metadata.Attempt{
			Order: a.Order, Provider: a.Provider, Model: a.ProviderModelID, KeyID: a.KeyID, KeyLabel: a.KeyLabel,
			Outcome: a.Outcome, ErrorClass: a.Class, SkipReason: a.SkipReason, ProviderErrorCode: a.Code, ErrorMessage: a.Message,
			HTTPStatus: a.HTTP, RetryAfterS: retryAfterSeconds(a.RetryAfter), LatencyMs: a.LatencyMs,
		}
		if alias {
			st := a.Step
			out[i].AliasStep = &st
		}
	}
	return out
}

func retryAfterSeconds(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	s := int(math.Ceil(d.Seconds()))
	if s < 1 {
		s = 1
	}
	return s
}

// trailJSON renders attempts per api.md (never provider bodies). Alias
// requests also show each attempt's alias step.
func trailJSON(attempts []routing.AttemptRecord, alias bool) []map[string]any {
	out := make([]map[string]any, 0, len(attempts))
	for _, a := range attempts {
		m := map[string]any{"provider": a.Provider, "key": a.KeyLabel, "outcome": a.Outcome}
		if alias {
			m["alias_step"] = a.Step
			m["model"] = a.Canonical
		}
		if a.Class != "" {
			m["class"] = a.Class
		}
		if a.SkipReason != "" {
			m["skip_reason"] = a.SkipReason
		}
		if s := retryAfterSeconds(a.RetryAfter); s > 0 {
			m["retry_after_s"] = s
		}
		out = append(out, m)
	}
	return out
}

type outcome struct {
	provider, providerModel, keyID, keyLabel string
	status                                   string // success | error
	httpStatus                               int
	errorCode                                string
	in, out                                  int
	cost                                     float64
	costSource                               pricing.Source
	attempts                                 []routing.AttemptRecord
}

// finish records the request log row, metrics and the request_completed line.
func (h *InferenceHandler) finish(rs *reqState, o outcome) {
	lat := time.Since(rs.start)
	provider := o.provider
	if provider == "" {
		provider = "none"
	}
	code := o.errorCode
	if o.status == "success" {
		code = "ok"
	}
	metrics.RequestsTotal.WithLabelValues(provider, o.status, code).Inc()
	if o.status == "success" && o.cost > 0 {
		metrics.SpendUSDTotal.WithLabelValues(provider).Add(o.cost)
	}
	metrics.RequestDuration.WithLabelValues(provider, strconv.FormatBool(rs.stream)).Observe(lat.Seconds())
	req := metadata.Request{
		RequestID: rs.id, OrgID: rs.orgID, TokenID: rs.tokenID, CanonicalModel: rs.canonical,
		Provider: provider, Model: o.providerModel, KeyID: o.keyID, KeyLabel: o.keyLabel,
		InputTokens: o.in, OutputTokens: o.out, LatencyMs: lat.Milliseconds(), CostUSD: o.cost, CostSource: string(o.costSource),
		Status: o.status, HTTPStatus: o.httpStatus, ErrorCode: o.errorCode, Stream: rs.stream,
		Attempts: toMetaAttempts(o.attempts, rs.alias != ""), Alias: rs.alias, Kind: rs.kind,
	}
	if rs.alias != "" && rs.aliasStep >= 0 {
		st := rs.aliasStep
		req.AliasStep = &st
	}
	if rs.ttft > 0 {
		ms := rs.ttft.Milliseconds()
		req.TTFTMs = &ms
	}
	h.recorder.Record(req)
	slog.Info("request_completed", "request_id", rs.id, "org_id", rs.orgID, "token_id", rs.tokenID, "token_name", rs.tokenName,
		"kind", rs.kindOrChat(), "canonical_model", rs.canonical, "alias", rs.alias, "alias_step", rs.aliasStep, "provider", provider, "provider_model_id", o.providerModel,
		"key_label", o.keyLabel, "attempts", len(o.attempts), "status", o.status, "error_code", o.errorCode,
		"latency_ms", lat.Milliseconds(), "ttft_ms", rs.ttft.Milliseconds(), "input_tokens", o.in, "output_tokens", o.out,
		"cost_usd", o.cost, "cost_source", string(o.costSource))
}

func (h *InferenceHandler) failEarly(w http.ResponseWriter, rs *reqState, status int, errType, code, message, param string) {
	h.setBaseHeaders(w, rs, 0)
	writeOpenAIError(w, status, errType, code, message, param, map[string]any{"request_id": rs.id, "attempts": []any{}})
	h.finish(rs, outcome{status: "error", httpStatus: status, errorCode: code})
}

// ---- handler ----

// ChatCompletions handles POST /v1/chat/completions.
func (h *InferenceHandler) ChatCompletions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rs := &reqState{id: "r0-" + strings.ReplaceAll(uuid.NewString(), "-", ""), start: time.Now(), aliasStep: -1}
	w.Header().Set("X-Router0-Request-Id", rs.id)

	p, ok := auth.PrincipalFromCtx(ctx)
	if !ok {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "Missing or invalid router0 token", "", nil)
		return
	}
	rs.orgID, rs.tokenID, rs.tokenName = p.OrgID, p.TokenID, p.TokenName

	var cr chatRequest
	body := http.MaxBytesReader(w, r.Body, maxRequestBody)
	if err := json.NewDecoder(body).Decode(&cr); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large",
				fmt.Sprintf("Request body exceeds %d MiB", maxRequestBody>>20), "", nil)
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Request body is not valid JSON", "", nil)
		return
	}
	cr.Model = strings.TrimSpace(cr.Model)
	if cr.Model == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_model", "The 'model' field is required", "model", nil)
		return
	}
	base, err := cr.toProvider()
	if err != nil {
		msg := "Message content must be a string or an array of text and image_url parts"
		code := "invalid_json"
		var ce *contentError
		if errors.As(err, &ce) {
			msg, code = ce.msg, ce.code
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", code, msg, "messages", nil)
		return
	}
	cr.Messages = nil // the raw content (possibly megabytes of base64) is no longer needed
	rs.requested, rs.stream = cr.Model, cr.Stream
	rs.canonical = cr.Model
	if param, msg := emptyMessage(base.Messages); param != "" {
		h.failEarly(w, rs, http.StatusBadRequest, "invalid_request_error", "empty_message", msg, param)
		return
	}

	override, unknown := routing.ParseProviderOverride(r.Header.Get(providersHeader))
	if unknown != "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_provider_override",
			fmt.Sprintf("Unknown provider %q in %s", unknown, providersHeader), "", nil)
		return
	}

	var policy tokens.Policy
	if h.budgets != nil {
		policy = h.budgets.Policy(ctx, rs.tokenID)
		if b := policy.Budget; b.Exceeded() {
			h.failEarly(w, rs, http.StatusPaymentRequired, "insufficient_credits", "token_budget_exceeded",
				fmt.Sprintf("This service token reached its monthly budget of $%.4f (estimated spend $%.6f this month). "+
					"It resets at 00:00 UTC on the 1st, or an org owner/admin can raise it on the Tokens page.", b.BudgetUSD, b.SpendUSD), "")
			return
		}
	}

	if h.aliases != nil {
		alias, err := h.aliases.Alias(ctx, rs.orgID, cr.Model)
		if err != nil {
			slog.Error("alias lookup failed", "request_id", rs.id, "error", err.Error())
			h.failEarly(w, rs, http.StatusServiceUnavailable, "upstream_error", "router_unavailable", "Routing is temporarily unavailable", "")
			return
		}
		if alias != nil {
			h.serveAlias(w, r, rs, &cr, base, alias, policy, override)
			return
		}
	}

	plan, secret, ok := h.modelPlan(ctx, w, rs, cr.Model, policy, override)
	if !ok {
		return
	}
	if cr.Stream {
		h.serveStream(w, r, rs, base, plan, secret, cr.StreamOptions != nil && cr.StreamOptions.IncludeUsage)
		return
	}
	h.serveBlocking(w, r, rs, base, plan, secret)
}

// emptyMessage finds a request no model can answer: no messages, or a user
// message without content (an empty or whitespace-only string and no image).
// Claude rejects those ("The content field in the Message object at messages.0
// is empty"), so router0 refuses them before routing, as the caller's error
// (SMA-204). Assistant tool calls and tool results may be empty. It returns
// the offending param and a message, or "" when the request is fine.
func emptyMessage(msgs []providers.ChatMessage) (param, msg string) {
	if len(msgs) == 0 {
		return "messages", "The 'messages' list is empty: send at least one message with content."
	}
	for i, m := range msgs {
		if m.Role == "user" && strings.TrimSpace(m.Content) == "" && len(m.Parts) == 0 {
			return fmt.Sprintf("messages[%d].content", i),
				fmt.Sprintf("Message %d (role user) has no content. Every user message needs text or an image; skip empty items instead of sending them.", i)
		}
	}
	return "", ""
}

func unknownProvider(name string) *providers.ProviderError {
	return &providers.ProviderError{Class: providers.ErrorClassTransient, Code: "unknown_provider", Message: "provider adapter not registered: " + name}
}

// failFinal writes the exhausted-plan error and records it.
func (h *InferenceHandler) failFinal(w http.ResponseWriter, rs *reqState, res routing.Result) {
	if res.Cancelled {
		h.finish(rs, outcome{status: "error", httpStatus: statusClientGone, errorCode: routing.CodeClientCancelled, attempts: res.Attempts})
		return
	}
	ge := routing.FinalError(res)
	h.setBaseHeaders(w, rs, len(res.Attempts))
	if ge.RetryAfterSeconds > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(ge.RetryAfterSeconds))
	}
	writeOpenAIError(w, ge.HTTP, ge.Type, ge.Code, ge.Message, ge.Param,
		map[string]any{"request_id": rs.id, "attempts": trailJSON(res.Attempts, rs.alias != "")})
	h.finish(rs, outcome{status: "error", httpStatus: ge.HTTP, errorCode: ge.Code, attempts: res.Attempts})
}

func setWinnerHeaders(w http.ResponseWriter, c *routing.Candidate, lat time.Duration) {
	w.Header().Set("X-Router0-Provider", c.Provider)
	w.Header().Set("X-Router0-Model", c.ProviderModelID)
	w.Header().Set("X-Router0-Key", c.KeyLabel)
	w.Header().Set("X-Router0-Latency-Ms", strconv.FormatInt(lat.Milliseconds(), 10))
}

// applyCompat adapts one attempt's request to the candidate's model (drops
// parameters the model rejects, rewrites a json_schema for Claude) and returns
// the dropped parameter names.
func applyCompat(req *providers.ChatRequest, c routing.Candidate) []string {
	dropped := providers.ApplyModelCompat(req)
	if len(dropped) > 0 {
		slog.Debug("params_dropped", "provider", c.Provider, "model", c.ProviderModelID, "params", strings.Join(dropped, ","))
	}
	return dropped
}

// relaxToolChoice handles a model that rejects forced tool use and has no
// compat rule yet: when err is that rejection, the attempt's tool_choice is
// relaxed to "auto" and the caller retries once on the same key.
func relaxToolChoice(req *providers.ChatRequest, err error, c routing.Candidate) bool {
	if !providers.IsForcedToolChoiceRejection(err) || !providers.RelaxForcedToolChoice(req) {
		return false
	}
	slog.Info("tool_choice_relaxed", "provider", c.Provider, "model", c.ProviderModelID)
	return true
}

func addDropped(dropped []string, p string) []string {
	if slices.Contains(dropped, p) {
		return dropped
	}
	out := append(slices.Clone(dropped), p)
	slices.Sort(out)
	return out
}

// setDroppedHeader reports parameters router0 removed because the serving
// model rejects them (X-Router0-Dropped-Params: temperature,top_p).
func setDroppedHeader(w http.ResponseWriter, dropped []string) {
	if len(dropped) > 0 {
		w.Header().Set("X-Router0-Dropped-Params", strings.Join(dropped, ","))
	}
}

// ---- non-streaming ----

func (h *InferenceHandler) serveBlocking(w http.ResponseWriter, r *http.Request, rs *reqState, base *providers.ChatRequest,
	plan []routing.Candidate, secret func(routing.Candidate) (string, error)) {
	ex := rs.executor(h.exec).ForRequest(rs.orgID, rs.requested, secret)
	var resp *providers.ChatResponse
	var dropped []string
	res := ex.Run(r.Context(), plan, func(ctx context.Context, c routing.Candidate, apiKey string) error {
		prov, err := providers.Get(c.Provider)
		if err != nil {
			return unknownProvider(c.Provider)
		}
		req := *base
		req.Model = c.ProviderModelID
		req.Stream = false
		dp := applyCompat(&req, c)
		out, err := prov.Complete(ctx, &req, apiKey)
		if err != nil && relaxToolChoice(&req, err, c) {
			dp = addDropped(dp, providers.ParamToolChoice)
			out, err = prov.Complete(ctx, &req, apiKey)
		}
		if err != nil {
			return err
		}
		resp, dropped = out, dp
		return nil
	})
	if res.Winner == nil || resp == nil {
		h.failFinal(w, rs, res)
		return
	}
	rs.adoptWinner(res.Winner)
	lat := time.Since(rs.start)
	h.setBaseHeaders(w, rs, len(res.Attempts))
	setWinnerHeaders(w, res.Winner, lat)
	setDroppedHeader(w, dropped)

	msg := map[string]any{"role": "assistant", "content": resp.Content}
	if len(resp.ToolCalls) > 0 {
		msg["tool_calls"] = resp.ToolCalls
		if resp.Content == "" {
			msg["content"] = nil
		}
	}
	finish := resp.FinishReason
	if finish == "" {
		finish = "stop"
		if len(resp.ToolCalls) > 0 {
			finish = "tool_calls"
		}
	}
	id := resp.ID
	if id == "" {
		id = "chatcmpl-" + strings.TrimPrefix(rs.id, "r0-")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": id, "object": "chat.completion", "created": time.Now().Unix(), "model": rs.canonical,
		"choices": []map[string]any{{"index": 0, "message": msg, "finish_reason": finish}},
		"usage": map[string]int{"prompt_tokens": resp.Usage.PromptTokens, "completion_tokens": resp.Usage.CompletionTokens,
			"total_tokens": resp.Usage.TotalTokens},
	})
	est := h.price(rs.orgID, res.Winner.Provider, res.Winner.ProviderModelID, resp.Usage.PromptTokens, resp.Usage.CompletionTokens, resp.Cost)
	h.finish(rs, outcome{
		provider: res.Winner.Provider, providerModel: res.Winner.ProviderModelID, keyID: res.Winner.KeyID, keyLabel: res.Winner.KeyLabel,
		status: "success", httpStatus: http.StatusOK, in: resp.Usage.PromptTokens, out: resp.Usage.CompletionTokens,
		cost: est.CostUSD, costSource: est.Source, attempts: res.Attempts,
	})
}

// ---- streaming ----

type committedStream struct {
	ch      <-chan providers.ChatChunk
	first   providers.ChatChunk
	cancel  context.CancelFunc
	dropped []string // request parameters dropped for the serving model
}

func (h *InferenceHandler) serveStream(w http.ResponseWriter, r *http.Request, rs *reqState, base *providers.ChatRequest,
	plan []routing.Candidate, secret func(routing.Candidate) (string, error), clientWantsUsage bool) {
	ctx := r.Context()
	ex := rs.executor(h.streamEx).ForRequest(rs.orgID, rs.requested, secret)
	var cs *committedStream
	defer func() {
		if cs != nil {
			cs.cancel()
		}
	}()

	res := ex.Run(ctx, plan, func(actx context.Context, c routing.Candidate, apiKey string) error {
		prov, err := providers.Get(c.Provider)
		if err != nil {
			return unknownProvider(c.Provider)
		}
		sctx, cancel := context.WithCancel(actx)
		var timedOut atomic.Bool
		timer := time.AfterFunc(h.firstB, func() { timedOut.Store(true); cancel() })
		fail := func(err error) error {
			timer.Stop()
			cancel()
			if timedOut.Load() && ctx.Err() == nil {
				return &providers.ProviderError{Class: providers.ErrorClassTransient, Code: "first_byte_timeout", Message: "no response from provider in time"}
			}
			return err
		}
		req := *base
		req.Model = c.ProviderModelID
		req.Stream = true
		dp := applyCompat(&req, c)
		ch, err := prov.Stream(sctx, &req, apiKey)
		if err != nil && relaxToolChoice(&req, err, c) {
			dp = addDropped(dp, providers.ParamToolChoice)
			ch, err = prov.Stream(sctx, &req, apiKey)
		}
		if err != nil {
			return fail(err)
		}
		select {
		case chunk, open := <-ch:
			switch {
			case !open:
				return fail(&providers.ProviderError{Class: providers.ErrorClassTransient, Code: "stream_interrupted", Message: "upstream closed before any data"})
			case chunk.Err != nil:
				return fail(chunk.Err)
			case chunk.Done:
				return fail(&providers.ProviderError{Class: providers.ErrorClassTransient, Code: "empty_stream", Message: "upstream sent no data"})
			}
			if !timer.Stop() { // the first-byte timer already fired
				return fail(nil)
			}
			cs = &committedStream{ch: ch, first: chunk, cancel: cancel, dropped: dp}
			return nil
		case <-sctx.Done():
			return fail(sctx.Err())
		}
	})
	if res.Winner == nil || cs == nil {
		h.failFinal(w, rs, res)
		return
	}

	// Commit: from here on there is no failover. The first upstream chunk has
	// arrived, so this is the request's time to first token.
	rs.ttft = time.Since(rs.start)
	win := res.Winner
	rs.adoptWinner(win)
	h.setBaseHeaders(w, rs, len(res.Attempts))
	setWinnerHeaders(w, win, time.Since(rs.start))
	setDroppedHeader(w, cs.dropped)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	flush := func() { _ = rc.Flush() }

	chunkID := "chatcmpl-" + strings.TrimPrefix(rs.id, "r0-")
	created := time.Now().Unix()
	sentRole := false
	var usage *providers.Usage
	var reportedCost float64
	emit := func(c providers.ChatChunk) {
		if c.Usage != nil {
			u := *c.Usage
			usage = &u
			if u.Cost > 0 {
				reportedCost = u.Cost
			}
		}
		if c.Cost > 0 {
			reportedCost = c.Cost
		}
		usageOnly := c.Usage != nil && c.Content == "" && len(c.ToolCalls) == 0 && c.FinishReason == ""
		if !usageOnly {
			delta := map[string]any{}
			if !sentRole {
				delta["role"] = "assistant"
				sentRole = true
			}
			if c.Content != "" {
				delta["content"] = c.Content
			}
			if len(c.ToolCalls) > 0 {
				delta["tool_calls"] = c.ToolCalls
			}
			var fr any
			if c.FinishReason != "" {
				fr = c.FinishReason
			}
			writeSSE(w, map[string]any{"id": chunkID, "object": "chat.completion.chunk", "created": created, "model": rs.canonical,
				"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": fr}}})
		}
		if c.Usage != nil && clientWantsUsage {
			writeSSE(w, map[string]any{"id": chunkID, "object": "chat.completion.chunk", "created": created, "model": rs.canonical,
				"choices": []any{}, "usage": c.Usage})
		}
		flush()
	}

	emit(cs.first)
	var streamErr *providers.ProviderError
loop:
	for c := range cs.ch {
		switch {
		case c.Err != nil:
			streamErr = c.Err
			break loop
		case c.Done:
			break loop
		}
		emit(c)
	}

	o := outcome{provider: win.Provider, providerModel: win.ProviderModelID, keyID: win.KeyID, keyLabel: win.KeyLabel,
		status: "success", httpStatus: http.StatusOK, attempts: res.Attempts}
	switch {
	case streamErr != nil:
		_, _ = fmt.Fprintf(w, "data: %s\n\n", mustJSON(map[string]any{"error": map[string]any{
			"type": "upstream_error", "code": "stream_interrupted", "message": "The upstream provider interrupted the stream."}}))
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		flush()
		ex.MarkFailure(ctx, *win, streamErr)
		o.status, o.errorCode = "error", "stream_interrupted"
		if n := len(o.attempts); n > 0 {
			last := o.attempts[n-1]
			last.Outcome, last.Class, last.HTTP, last.Code, last.Message = routing.OutcomeError, string(streamErr.Class), streamErr.HTTP, streamErr.Code, streamErr.Message
			o.attempts = append(append([]routing.AttemptRecord{}, o.attempts[:n-1]...), last)
		}
		slog.Warn("attempt_failed", "provider", win.Provider, "key_label", win.KeyLabel, "class", streamErr.Class, "code", streamErr.Code, "mid_stream", true)
	case ctx.Err() != nil:
		o.status, o.errorCode, o.httpStatus = "error", routing.CodeClientCancelled, statusClientGone
	default:
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		flush()
	}
	if usage != nil {
		o.in, o.out = usage.PromptTokens, usage.CompletionTokens
	}
	est := h.price(rs.orgID, win.Provider, win.ProviderModelID, o.in, o.out, reportedCost)
	o.cost, o.costSource = est.CostUSD, est.Source
	h.finish(rs, o)
}

func writeSSE(w http.ResponseWriter, v any) {
	_, _ = fmt.Fprintf(w, "data: %s\n\n", mustJSON(v))
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(`{}`)
	}
	return b
}

// price estimates a request's cost (internal/pricing): the provider-reported
// cost, else the org catalog's per-model listing price, else router0's built-in
// table, else unknown (0, shown as "unpriced"). Budgets are built on these.
func (h *InferenceHandler) price(orgID, provider, model string, in, out int, reported float64) pricing.Estimate {
	var cat pricing.CatalogPricer
	if h.pricing != nil {
		cat = func(orgID, provider, model string) (float64, float64, bool) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			return h.pricing.Pricing(ctx, orgID, provider, model)
		}
	}
	return pricing.Request(orgID, provider, model, in, out, reported, time.Now(), cat)
}
