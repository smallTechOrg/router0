package mockprovider

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
)

// EmbeddingTokensPerInput is the prompt_tokens the mock reports per input.
const EmbeddingTokensPerInput = 3

// DefaultEmbeddingDims is the vector length when the request has no dimensions.
const DefaultEmbeddingDims = 8

// EmbeddingValue is the mock's vector element j of input i (deterministic, so
// tests can check order).
func EmbeddingValue(i, j int) float32 { return float32(i) + float32(j)/100 }

// embeddings serves the OpenAI-style POST /embeddings: the same key-scripted
// behaviours as chat (and a 503 for any model id containing "fail-"); on success one vector per input, element j of input i =
// EmbeddingValue(i, j), float or base64 as asked.
func (m *Mock) embeddings(w http.ResponseWriter, r *http.Request) {
	key := bearerKey(r)
	raw := readBody(r)
	var req struct {
		Model          string          `json:"model"`
		Input          json.RawMessage `json:"input"`
		Dimensions     int             `json:"dimensions"`
		EncodingFormat string          `json:"encoding_format"`
	}
	_ = json.Unmarshal(raw, &req)
	m.record(Call{Key: key, Path: "/embeddings", Model: req.Model, Body: raw})
	name, secs := behaviour(m.behaviourKey(key))
	if strings.Contains(req.Model, "fail-") { // scripted per model: e.g. acme/fail-embed always 503s
		name = "503"
	}
	switch name {
	case "ok", "midstream":
	case "429":
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		m.writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "rate_limit_error", 429, "")
		return
	case "402", "credits":
		m.writeError(w, http.StatusPaymentRequired, "insufficient_credits", "insufficient_credits", 402, "")
		return
	case "500":
		m.writeError(w, http.StatusInternalServerError, "internal_error", "server_error", 500, "")
		return
	case "503", "529":
		m.writeError(w, http.StatusServiceUnavailable, "service_unavailable", "server_error", 503, "")
		return
	case "404":
		m.writeError(w, http.StatusNotFound, "model_not_found", "invalid_request_error", 404, "")
		return
	case "400":
		m.writeError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", 400, "")
		return
	default:
		m.writeError(w, http.StatusUnauthorized, "invalid_api_key", "authentication_error", 401, "")
		return
	}
	n := 1
	var arr []json.RawMessage
	if json.Unmarshal(req.Input, &arr) == nil && len(arr) > 0 && (arr[0][0] == '"' || arr[0][0] == '[') {
		n = len(arr)
	}
	dims := req.Dimensions
	if dims <= 0 {
		dims = DefaultEmbeddingDims
	}
	data := make([]map[string]any, n)
	for i := n - 1; i >= 0; i-- { // listed in reverse: callers must order by index
		vec := make([]float32, dims)
		for j := range vec {
			vec[j] = EmbeddingValue(i, j)
		}
		var v any = vec
		if req.EncodingFormat == "base64" {
			buf := make([]byte, 4*dims)
			for j, f := range vec {
				binary.LittleEndian.PutUint32(buf[4*j:], math.Float32bits(f))
			}
			v = base64.StdEncoding.EncodeToString(buf)
		}
		data[n-1-i] = map[string]any{"object": "embedding", "index": i, "embedding": v}
	}
	toks := n * EmbeddingTokensPerInput
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "model": req.Model, "data": data,
		"usage": map[string]int{"prompt_tokens": toks, "total_tokens": toks}})
}

// EmbeddingCalls is the number of embeddings requests received with exactly this key.
func (m *Mock) EmbeddingCalls(key string) int { return m.count(key, "/embeddings") }
