package providers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
)

// EmbeddingRequest is the unified embeddings request passed to adapters.
// Input is the caller's validated OpenAI `input` (a string, an array of
// strings, an array of token ids or an array of token-id arrays), forwarded
// unchanged.
type EmbeddingRequest struct {
	Model          string          `json:"model"`
	Input          json.RawMessage `json:"input"`
	Dimensions     *int            `json:"dimensions,omitempty"`
	EncodingFormat string          `json:"encoding_format,omitempty"` // "float" | "base64"; "" = provider default (float)
	User           string          `json:"user,omitempty"`
}

// Embedding is one vector of a response. Vector holds the JSON value exactly
// as the caller should receive it: an array of numbers (encoding_format
// float) or a base64 string of little-endian float32s (base64).
type Embedding struct {
	Index  int
	Vector json.RawMessage
}

// EmbeddingResponse is a successful embeddings response.
type EmbeddingResponse struct {
	Model string
	Data  []Embedding // in input order (sorted by index)
	Usage Usage       // PromptTokens / TotalTokens; Cost when the provider reports it
}

// Embedder is implemented by adapters that serve OpenAI-style embeddings.
// Providers without it are left out of /v1/embeddings plans.
type Embedder interface {
	Embed(ctx context.Context, req *EmbeddingRequest, apiKey string) (*EmbeddingResponse, error)
}

// SupportsEmbeddings reports whether the provider (id or alias) has an
// embeddings adapter.
func SupportsEmbeddings(name string) bool {
	p, err := Get(name)
	if err != nil {
		return false
	}
	_, ok := p.(Embedder)
	return ok
}

type openAIEmbeddingResponse struct {
	Model string `json:"model"`
	Data  []struct {
		Index     int             `json:"index"`
		Embedding json.RawMessage `json:"embedding"`
	} `json:"data"`
	Usage openAIUsage `json:"usage"`
	Cost  flexCost    `json:"cost"`
}

// doOpenAIEmbed calls an OpenAI-compatible POST {base}/embeddings. The
// returned vectors are normalised to req.EncodingFormat (a provider that
// ignores encoding_format is converted here), so callers always get what they
// asked for.
func doOpenAIEmbed(ctx context.Context, baseURL, apiKey string, req *EmbeddingRequest, extraHeaders map[string]string, cls Classifier) (*EmbeddingResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	for k, v := range extraHeaders {
		httpReq.Header.Set(k, v)
	}
	resp, err := doRequest(ctx, httpReq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, failureFromResponse(resp, cls)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	if err != nil {
		if pe, cancelled := TransportError(ctx, err); !cancelled {
			return nil, pe
		}
		return nil, context.Canceled
	}
	if pe := classify200(cls, resp.Header, raw); pe != nil {
		return nil, pe
	}
	observeResponseFields(httpReq.URL.Host, "embeddings", raw)
	var r openAIEmbeddingResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, invalidEmbedding("provider returned an unparseable embeddings response")
	}
	out := &EmbeddingResponse{Model: r.Model, Usage: *r.Usage.toUsage(r.Cost)}
	if out.Usage.TotalTokens == 0 {
		out.Usage.TotalTokens = out.Usage.PromptTokens
	}
	seen := map[int]bool{}
	for i, d := range r.Data {
		idx := d.Index
		if seen[idx] || idx < 0 || idx >= len(r.Data) {
			idx = i // tolerate missing or duplicate indexes: keep the listed order
		}
		seen[idx] = true
		v, err := encodeVector(d.Embedding, req.EncodingFormat)
		if err != nil {
			return nil, invalidEmbedding("provider returned an embedding router0 cannot read")
		}
		out.Data = append(out.Data, Embedding{Index: idx, Vector: v})
	}
	sortEmbeddings(out.Data)
	return out, nil
}

func invalidEmbedding(msg string) *ProviderError {
	return &ProviderError{Class: ErrorClassTransient, HTTP: http.StatusOK, Code: "invalid_response", Message: msg}
}

func sortEmbeddings(d []Embedding) {
	sort.SliceStable(d, func(i, j int) bool { return d[i].Index < d[j].Index })
}

// encodeVector returns v in the wanted encoding: "base64" = a JSON string of
// little-endian float32s (OpenAI's format), anything else = a JSON number
// array. A value already in the wanted form is returned unchanged.
func encodeVector(v json.RawMessage, format string) (json.RawMessage, error) {
	t := bytes.TrimSpace(v)
	if len(t) == 0 {
		return nil, errBadVector
	}
	isString := t[0] == '"'
	if format == "base64" {
		if isString {
			return t, nil
		}
		var fs []float64
		if err := json.Unmarshal(t, &fs); err != nil {
			return nil, err
		}
		buf := make([]byte, 4*len(fs))
		for i, f := range fs {
			binary.LittleEndian.PutUint32(buf[4*i:], math.Float32bits(float32(f)))
		}
		return json.Marshal(base64.StdEncoding.EncodeToString(buf))
	}
	if !isString {
		if t[0] != '[' {
			return nil, errBadVector
		}
		return t, nil
	}
	var s string
	if err := json.Unmarshal(t, &s); err != nil {
		return nil, err
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b)%4 != 0 {
		return nil, errBadVector
	}
	fs := make([]float32, len(b)/4)
	for i := range fs {
		fs[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return json.Marshal(fs)
}

type badVector struct{}

func (badVector) Error() string { return "malformed embedding vector" }

var errBadVector error = badVector{}
