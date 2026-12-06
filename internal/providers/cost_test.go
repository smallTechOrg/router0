package providers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFlexCost(t *testing.T) {
	for in, want := range map[string]float64{`0.0012`: 0.0012, `"0.0012"`: 0.0012, `null`: 0, `"x"`: 0, `-1`: 0, `""`: 0} {
		var c flexCost
		if err := json.Unmarshal([]byte(in), &c); err != nil || float64(c) != want {
			t.Errorf("%s: got %v err %v", in, c, err)
		}
	}
}

// OpenRouter-style usage.cost and a top-level cost are both read; usage.cost wins.
func TestOpenAICompleteReadsProviderCost(t *testing.T) {
	for name, body := range map[string]string{
		"usage.cost":    `{"id":"x","choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5,"cost":0.00042}}`,
		"top-level str": `{"id":"x","choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5},"cost":"0.00042"}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
		resp, err := doOpenAIComplete(context.Background(), srv.URL, "k", &ChatRequest{Model: "m"}, nil, nil)
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.Cost != 0.00042 || resp.Usage.Cost != 0.00042 || resp.Usage.PromptTokens != 3 {
			t.Errorf("%s: cost=%v usage=%+v", name, resp.Cost, resp.Usage)
		}
	}
}

// Mesh streams a chunk-level `cost` string next to the final usage.
func TestOpenAIStreamReadsChunkCost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
			"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":1,\"total_tokens\":5},\"cost\":\"0.000031\"}\n\n" +
			"data: [DONE]\n\n"))
	}))
	defer srv.Close()
	ch, err := doOpenAIStream(context.Background(), srv.URL, "k", &ChatRequest{Model: "m"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var u *Usage
	for c := range ch {
		if c.Usage != nil {
			u = c.Usage
		}
	}
	if u == nil || u.Cost != 0.000031 || u.PromptTokens != 4 {
		t.Fatalf("usage %+v", u)
	}
	// Never serialised to clients.
	b, _ := json.Marshal(u)
	if string(b) != `{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5}` {
		t.Fatalf("usage JSON leaks cost: %s", b)
	}
}
