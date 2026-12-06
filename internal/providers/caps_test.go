package providers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func capStr(b *bool) string {
	if b == nil {
		return "unknown"
	}
	if *b {
		return "yes"
	}
	return "no"
}

func caps3(c ModelCaps) [3]string {
	return [3]string{capStr(c.Vision), capStr(c.Tools), capStr(c.JSON)}
}

func TestMeshAPIListModelsCapabilities(t *testing.T) {
	body := `[
	 {"id":"anthropic/claude-haiku-4.5","model_type":"text","supports_completions_api":true,"supports_tools":true,
	  "input_modalities":["text","image"],"supported_parameters":["tools","response_format","max_tokens"]},
	 {"id":"mistral/mistral-7b-instruct-v0","model_type":"text","supports_completions_api":true,"supports_tools":false,"input_modalities":["text"]},
	 {"id":"x/bare","model_type":"text"},
	 {"id":"x/flags","model_type":"text","supports_vision":true,"supports_json_mode":true}]`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
	defer srv.Close()
	t.Setenv("MESHAPI_BASE_URL", srv.URL+"/v1")
	p, _ := Get("meshapi")
	ms, err := p.ListModels(context.Background(), "rsk_test")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][3]string{
		"anthropic/claude-haiku-4.5":     {"yes", "yes", "yes"},
		"mistral/mistral-7b-instruct-v0": {"no", "no", "unknown"},
		"x/bare":                         {"unknown", "unknown", "unknown"},
		"x/flags":                        {"yes", "unknown", "yes"},
	}
	for _, m := range ms {
		if got := caps3(m.Caps); got != want[m.ID] {
			t.Errorf("%s: %v want %v", m.ID, got, want[m.ID])
		}
	}
}

func TestOpenRouterListModelsCapabilities(t *testing.T) {
	body := `{"data":[
	 {"id":"openai/gpt-4o","architecture":{"input_modalities":["text","image"]},"supported_parameters":["tools","structured_outputs"]},
	 {"id":"meta-llama/llama-3.3-70b-instruct","architecture":{"input_modalities":["text"]},"supported_parameters":["max_tokens"]},
	 {"id":"x/none"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
	defer srv.Close()
	t.Setenv("OPENROUTER_BASE_URL", srv.URL)
	p, _ := Get("openrouter")
	ms, err := p.ListModels(context.Background(), "k")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][3]string{
		"openai/gpt-4o":                     {"yes", "yes", "yes"},
		"meta-llama/llama-3.3-70b-instruct": {"no", "no", "no"},
		"x/none":                            {"unknown", "unknown", "unknown"},
	}
	for _, m := range ms {
		if got := caps3(m.Caps); got != want[m.ID] {
			t.Errorf("%s: %v want %v", m.ID, got, want[m.ID])
		}
	}
}

func TestAnthropicListModelsCapabilities(t *testing.T) {
	anthServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[
		 {"id":"claude-haiku-4-5","capabilities":{"image_input":{"supported":true},"structured_outputs":{"supported":true}}},
		 {"id":"claude-text-only","capabilities":{"image_input":{"supported":false}}},
		 {"id":"claude-sonnet-5-5"},
		 {"id":"claude-no-so","capabilities":{"structured_outputs":{"supported":false}}},
		 {"id":"claude-old"}],"has_more":false}`))
	})
	ms, err := anthProvider(t).ListModels(context.Background(), "k")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][3]string{
		// json: the Models API's structured_outputs flag, else the model-family rule
		"claude-haiku-4-5":  {"yes", "yes", "yes"},
		"claude-text-only":  {"no", "yes", "unknown"},
		"claude-sonnet-5-5": {"unknown", "yes", "yes"},
		"claude-no-so":      {"unknown", "yes", "no"},
		"claude-old":        {"unknown", "yes", "unknown"},
	}
	for _, m := range ms {
		if got := caps3(m.Caps); got != want[m.ID] {
			t.Errorf("%s: %v want %v", m.ID, got, want[m.ID])
		}
	}
}
