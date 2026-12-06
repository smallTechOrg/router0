package providers

import (
	"context"
	"net/http"
	"strings"
)

type GroqProvider struct{}

func init() { Register(&GroqProvider{}) }

// Classify applies Groq-specific rules on top of the generic ones.
func (g *GroqProvider) Classify(status int, h http.Header, body []byte) *ProviderError {
	pe := Classify(status, h, body)
	switch {
	case status == 498: // flex-tier capacity exceeded
		pe.Class = ErrorClassTransient
	case status == 400 && pe.Code == "organization_restricted":
		pe.Class = ErrorClassAuth
	}
	return pe
}

func (g *GroqProvider) Name() string { return "groq" }

func (g *GroqProvider) DefaultModels() []string {
	return []string{"llama-3.3-70b-versatile", "llama-3.1-8b-instant"}
}

func (g *GroqProvider) baseURL() string {
	return envOrDef("GROQ_BASE_URL", "https://api.groq.com/openai/v1")
}

func (g *GroqProvider) Complete(ctx context.Context, req *ChatRequest, apiKey string) (*ChatResponse, error) {
	return doOpenAIComplete(ctx, g.baseURL(), apiKey, req, nil, g)
}

func (g *GroqProvider) Stream(ctx context.Context, req *ChatRequest, apiKey string) (<-chan ChatChunk, error) {
	return doOpenAIStream(ctx, g.baseURL(), apiKey, req, nil, g)
}

func (g *GroqProvider) HealthCheck(ctx context.Context, apiKey string) (*HealthResult, error) {
	return doOpenAIHealthCheck(ctx, g.baseURL(), apiKey, "llama-3.3-70b-versatile", nil, g)
}

func (g *GroqProvider) ProbeModel(ctx context.Context, apiKey, model string) (*HealthResult, error) {
	return doOpenAIProbeModel(ctx, g.baseURL(), apiKey, model, nil, g)
}

// Groq list prices live in internal/pricing (built-in table); the model listing carries none.

func (g *GroqProvider) ListModels(ctx context.Context, apiKey string) ([]ModelInfo, error) {
	raw, err := doListModelsOpenAI(ctx, g.baseURL(), apiKey, nil, g)
	if err != nil {
		return nil, err
	}
	models := make([]ModelInfo, 0, len(raw))
	for _, m := range raw {
		id := jsonStr(m, "id")
		// Skip audio/transcription/guard models
		if isNonChatModel(id) {
			continue
		}
		paramB, arch := LookupModelMeta(id)
		info := ModelInfo{
			ID:                id,
			DisplayName:       id,
			ContextWindow:     jsonInt(m, "context_window"),
			MaxOutputTokens:   8192,
			SupportsStreaming: true,
			ParameterCountB:   paramB,
			Architecture:      arch,
			Extra:             map[string]any{"owned_by": jsonStr(m, "owned_by")},
		}
		models = append(models, info)
	}
	return models, nil
}

func isNonChatModel(id string) bool {
	for _, prefix := range []string{"whisper", "distil-whisper"} {
		if strings.HasPrefix(id, prefix) {
			return true
		}
	}
	return false
}
