package providers

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEncodeVector(t *testing.T) {
	f, err := encodeVector(json.RawMessage(`[0.5, -1.25]`), "base64")
	if err != nil {
		t.Fatal(err)
	}
	var s string
	_ = json.Unmarshal(f, &s)
	b, _ := base64.StdEncoding.DecodeString(s)
	if len(b) != 8 || math.Float32frombits(binary.LittleEndian.Uint32(b[4:])) != -1.25 {
		t.Fatalf("float -> base64: %s", f)
	}
	back, err := encodeVector(f, "float")
	if err != nil || string(back) != `[0.5,-1.25]` {
		t.Fatalf("base64 -> float: %s %v", back, err)
	}
	if same, _ := encodeVector(json.RawMessage(`[1,2]`), ""); string(same) != `[1,2]` {
		t.Fatalf("float unchanged: %s", same)
	}
	for _, bad := range []string{`{}`, `"%%%"`, `"AAA="`, ``} {
		if _, err := encodeVector(json.RawMessage(bad), "float"); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestMeshEmbed(t *testing.T) {
	var got map[string]any
	var hdr http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		hdr = r.Header.Clone()
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		// Out of order, with a reported cost.
		_, _ = io.WriteString(w, `{"object":"list","model":"openai/text-embedding-3-small",
			"data":[{"object":"embedding","index":1,"embedding":[0.2]},{"object":"embedding","index":0,"embedding":[0.1]}],
			"usage":{"prompt_tokens":4,"total_tokens":4,"cost":"0.0000008"}}`)
	}))
	defer srv.Close()
	t.Setenv("MESHAPI_BASE_URL", srv.URL+"/v1")
	dims := 1
	out, err := (&MeshAPIProvider{}).Embed(context.Background(), &EmbeddingRequest{Model: "openai/text-embedding-3-small",
		Input: json.RawMessage(`["a","b"]`), Dimensions: &dims, EncodingFormat: "float", User: "u1"}, "rsk_test")
	if err != nil {
		t.Fatal(err)
	}
	if hdr.Get("Authorization") != "Bearer rsk_test" || hdr.Get("X-Mesh-Version") != meshAPIVersion {
		t.Fatalf("headers: %v", hdr)
	}
	if got["model"] != "openai/text-embedding-3-small" || got["dimensions"] != float64(1) || got["encoding_format"] != "float" || got["user"] != "u1" {
		t.Fatalf("request: %v", got)
	}
	if len(out.Data) != 2 || string(out.Data[0].Vector) != "[0.1]" || out.Data[1].Index != 1 ||
		out.Usage.PromptTokens != 4 || out.Usage.TotalTokens != 4 || out.Usage.Cost != 0.0000008 {
		t.Fatalf("response: %+v", out)
	}
}

func TestEmbedErrorsClassified(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"rate_limit_exceeded","message":"RPM limit"}}`)
	}))
	defer srv.Close()
	t.Setenv("MESHAPI_BASE_URL", srv.URL)
	_, err := (&MeshAPIProvider{}).Embed(context.Background(), &EmbeddingRequest{Model: "m", Input: json.RawMessage(`"a"`)}, "k")
	pe, ok := err.(*ProviderError)
	if !ok || pe.Class != ErrorClassRateLimit || pe.RetryAfter.Seconds() != 7 {
		t.Fatalf("429: %v", err)
	}
	if !SupportsEmbeddings("mesh") || SupportsEmbeddings("anthropic") || SupportsEmbeddings("nosuch") {
		t.Fatal("SupportsEmbeddings")
	}
	if strings.Contains(pe.Error(), "RPM") {
		t.Fatal("provider message leaked into Error()")
	}
}
