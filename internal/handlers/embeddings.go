package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/zer0-router/zer0/internal/auth"
	"github.com/zer0-router/zer0/internal/catalog"
	"github.com/zer0-router/zer0/internal/providers"
	"github.com/zer0-router/zer0/internal/routing"
	"github.com/zer0-router/zer0/internal/tokens"
)

// MaxEmbeddingInputs caps the number of inputs in one embeddings request
// (OpenAI's limit).
const MaxEmbeddingInputs = 2048

// embeddingRequest is the OpenAI embeddings request as received.
type embeddingRequest struct {
	Model          string          `json:"model"`
	Input          json.RawMessage `json:"input"`
	Dimensions     *int            `json:"dimensions"`
	EncodingFormat *string         `json:"encoding_format"`
	User           string          `json:"user"`
}

// paramError is a 400 invalid_parameter for one request field.
type paramError struct{ param, msg string }

func (e *paramError) Error() string { return e.msg }

// countInputs validates input and returns how many vectors it asks for: a
// non-empty string (1), an array of non-empty strings, an array of token ids
// (1) or an array of non-empty token-id arrays.
func countInputs(raw json.RawMessage) (int, error) {
	bad := func(msg string) (int, error) { return 0, &paramError{"input", msg} }
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || string(t) == "null" {
		return bad("The 'input' field is required")
	}
	const shape = "'input' must be a string, an array of strings, an array of token ids, or an array of token-id arrays"
	switch t[0] {
	case '"':
		var s string
		if json.Unmarshal(t, &s) != nil {
			return bad(shape)
		}
		if s == "" {
			return bad("'input' must not be an empty string")
		}
		return 1, nil
	case '[':
	default:
		return bad(shape)
	}
	var items []json.RawMessage
	if json.Unmarshal(t, &items) != nil {
		return bad(shape)
	}
	if len(items) == 0 {
		return bad("'input' must not be an empty array")
	}
	first := bytes.TrimSpace(items[0])
	switch {
	case len(first) > 0 && first[0] == '"':
		var ss []string
		if json.Unmarshal(t, &ss) != nil {
			return bad(shape)
		}
		for i, s := range ss {
			if s == "" {
				return bad(fmt.Sprintf("'input[%d]' must not be an empty string", i))
			}
		}
		n := len(ss)
		if n > MaxEmbeddingInputs {
			return bad(fmt.Sprintf("'input' has %d items; at most %d per request", n, MaxEmbeddingInputs))
		}
		return n, nil
	case len(first) > 0 && first[0] == '[':
		var tt [][]int64
		if json.Unmarshal(t, &tt) != nil {
			return bad(shape)
		}
		for i, ids := range tt {
			if len(ids) == 0 {
				return bad(fmt.Sprintf("'input[%d]' must not be an empty array", i))
			}
		}
		if len(tt) > MaxEmbeddingInputs {
			return bad(fmt.Sprintf("'input' has %d items; at most %d per request", len(tt), MaxEmbeddingInputs))
		}
		return len(tt), nil
	default:
		var ids []int64
		if json.Unmarshal(t, &ids) != nil {
			return bad(shape)
		}
		return 1, nil
	}
}

// toProvider validates the request and returns the provider request and the
// number of inputs.
func (er *embeddingRequest) toProvider() (*providers.EmbeddingRequest, int, error) {
	n, err := countInputs(er.Input)
	if err != nil {
		return nil, 0, err
	}
	out := &providers.EmbeddingRequest{Input: er.Input, User: er.User}
	if er.Dimensions != nil {
		if *er.Dimensions < 1 {
			return nil, 0, &paramError{"dimensions", "'dimensions' must be a positive integer"}
		}
		d := *er.Dimensions
		out.Dimensions = &d
	}
	if er.EncodingFormat != nil {
		switch f := strings.TrimSpace(*er.EncodingFormat); f {
		case "float", "base64":
			out.EncodingFormat = f
		default:
			return nil, 0, &paramError{"encoding_format", "'encoding_format' must be \"float\" or \"base64\""}
		}
	}
	return out, n, nil
}

// Embeddings handles POST /v1/embeddings: OpenAI-compatible embeddings,
// routed like chat (aliases with the embedding capability, plain embedding
// model names, provider order, failover, cooldowns, budgets, allowlists,
// request log and X-Router0-* headers).
func (h *InferenceHandler) Embeddings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rs := &reqState{id: "r0-" + strings.ReplaceAll(uuid.NewString(), "-", ""), start: time.Now(), aliasStep: -1, kind: catalog.KindEmbedding}
	w.Header().Set("X-Router0-Request-Id", rs.id)

	p, ok := auth.PrincipalFromCtx(ctx)
	if !ok {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "Missing or invalid router0 token", "", nil)
		return
	}
	rs.orgID, rs.tokenID, rs.tokenName = p.OrgID, p.TokenID, p.TokenName

	var er embeddingRequest
	body := http.MaxBytesReader(w, r.Body, maxRequestBody)
	if err := json.NewDecoder(body).Decode(&er); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large",
				fmt.Sprintf("Request body exceeds %d MiB", maxRequestBody>>20), "", nil)
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Request body is not valid JSON", "", nil)
		return
	}
	er.Model = strings.TrimSpace(er.Model)
	if er.Model == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_model", "The 'model' field is required", "model", nil)
		return
	}
	base, n, err := er.toProvider()
	if err != nil {
		var pe *paramError
		if errors.As(err, &pe) {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_parameter", pe.msg, pe.param, nil)
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Request body is not valid JSON", "", nil)
		return
	}
	rs.requested, rs.canonical = er.Model, er.Model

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

	var plan []routing.Candidate
	var secret secretFunc
	var alias *catalog.Alias
	if h.aliases != nil {
		alias, err = h.aliases.Alias(ctx, rs.orgID, er.Model)
		if err != nil {
			slog.Error("alias lookup failed", "request_id", rs.id, "error", err.Error())
			h.failEarly(w, rs, http.StatusServiceUnavailable, "upstream_error", "router_unavailable", "Routing is temporarily unavailable", "")
			return
		}
	}
	if alias != nil {
		rs.alias, rs.canonical = alias.Alias, alias.CanonicalModel
		if !alias.EmbeddingOnly() {
			h.failEarly(w, rs, http.StatusBadRequest, "invalid_request_error", "capability_not_supported",
				fmt.Sprintf("The alias '%s' is a chat alias; it cannot serve embeddings (it declares: %s). Use an embedding model or an alias that declares embedding.",
					alias.Alias, strings.Join(declared(alias), ", ")), "model")
			return
		}
		if !aliasAllowed(policy, alias) {
			h.failEarly(w, rs, http.StatusForbidden, "invalid_request_error", "model_not_allowed",
				fmt.Sprintf("This service token may not use model %q. An org owner/admin can change its allowed models on the Tokens page.", er.Model), "model")
			return
		}
		plan, secret, ok = h.aliasPlan(ctx, w, rs, alias, nil, override)
	} else {
		plan, secret, ok = h.modelPlan(ctx, w, rs, er.Model, policy, override)
	}
	if !ok {
		return
	}
	h.serveEmbeddings(w, r, rs, base, n, plan, secret)
}

func (h *InferenceHandler) serveEmbeddings(w http.ResponseWriter, r *http.Request, rs *reqState, base *providers.EmbeddingRequest,
	n int, plan []routing.Candidate, secret secretFunc) {
	ex := rs.executor(h.exec).ForRequest(rs.orgID, rs.requested, secret)
	var resp *providers.EmbeddingResponse
	res := ex.Run(r.Context(), plan, func(ctx context.Context, c routing.Candidate, apiKey string) error {
		prov, err := providers.Get(c.Provider)
		if err != nil {
			return unknownProvider(c.Provider)
		}
		emb, ok := prov.(providers.Embedder)
		if !ok {
			return &providers.ProviderError{Class: providers.ErrorClassTransient, Code: "embeddings_not_supported",
				Message: "router0 cannot call " + c.Provider + " for embeddings"}
		}
		req := *base
		req.Model = c.ProviderModelID
		out, err := emb.Embed(ctx, &req, apiKey)
		if err != nil {
			return err
		}
		if len(out.Data) != n {
			return &providers.ProviderError{Class: providers.ErrorClassTransient, HTTP: http.StatusOK, Code: "invalid_response",
				Message: fmt.Sprintf("provider returned %d embeddings for %d inputs", len(out.Data), n)}
		}
		resp = out
		return nil
	})
	if res.Winner == nil || resp == nil {
		h.failFinal(w, rs, res)
		return
	}
	rs.adoptWinner(res.Winner)
	h.setBaseHeaders(w, rs, len(res.Attempts))
	setWinnerHeaders(w, res.Winner, time.Since(rs.start))

	data := make([]map[string]any, len(resp.Data))
	for i, d := range resp.Data {
		data[i] = map[string]any{"object": "embedding", "index": i, "embedding": d.Vector}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list", "data": data, "model": rs.canonical,
		"usage": map[string]int{"prompt_tokens": resp.Usage.PromptTokens, "total_tokens": resp.Usage.TotalTokens},
	})
	est := h.price(rs.orgID, res.Winner.Provider, res.Winner.ProviderModelID, resp.Usage.PromptTokens, 0, resp.Usage.Cost)
	h.finish(rs, outcome{
		provider: res.Winner.Provider, providerModel: res.Winner.ProviderModelID, keyID: res.Winner.KeyID, keyLabel: res.Winner.KeyLabel,
		status: "success", httpStatus: http.StatusOK, in: resp.Usage.PromptTokens,
		cost: est.CostUSD, costSource: est.Source, attempts: res.Attempts,
	})
}
