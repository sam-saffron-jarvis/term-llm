package embedding

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestNamedProviderEmbeds(t *testing.T) {
	const qwen = "Qwen/Qwen3-Embedding-8B"
	for _, tc := range []struct{ name, key, spec, auth, model, input string }{
		{"key and configured model", "k", "tei", "Bearer k", qwen, "Instruct: Given a user question, retrieve relevant passages that answer it\nQuery: hi"},
		{"no key and model override", "", "tei:bge-m3", "", "bge-m3", "hi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var got openAICompatibleEmbedRequest
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Error(err)
				}
				if r.URL.Path != "/v1/embeddings" || r.Header.Get("Authorization") != tc.auth || r.Header.Get("X-Team") != "search" {
					t.Errorf("request = %s %v", r.URL.Path, r.Header)
				}
				if got.Model != tc.model || len(got.Input) != 1 || got.Input[0] != tc.input {
					t.Errorf("body = %+v", got)
				}
				_, _ = w.Write([]byte(`{"model":"served","data":[{"index":0,"embedding":[1,2]}]}`))
			}))
			defer server.Close()
			cfg := &config.Config{}
			cfg.Embed.Provider = tc.spec
			cfg.Embed.Providers = map[string]config.EmbedProviderConfig{"tei": {
				BaseURL: server.URL + "/v1", APIKey: tc.key, Model: qwen, Headers: map[string]string{"X-Team": "search"},
			}}
			p, err := NewEmbeddingProvider(cfg, "")
			must.NoErr(t, err)
			result, err := p.Embed(context.Background(), EmbedRequest{Texts: []string{"hi"}, TaskType: "RETRIEVAL_QUERY"})
			if err != nil || result.Dimensions != 2 || p.Name() != "tei" || p.DefaultModel() != tc.model {
				t.Fatalf("result = %+v, %v", result, err)
			}
		})
	}
}

func TestNamedProviderRequiresModel(t *testing.T) {
	cfg := &config.Config{}
	cfg.Embed.Providers = map[string]config.EmbedProviderConfig{"tei": {BaseURL: "https://tei.example.test/v1"}}
	if _, err := NewEmbeddingProvider(cfg, "tei"); err == nil || !strings.Contains(err.Error(), "embed.providers.tei.model") {
		t.Fatalf("missing model error = %v", err)
	}
}

func TestNewEmbeddingProviderUsesConfiguredModel(t *testing.T) {
	cfg := &config.Config{}
	cfg.Embed.OpenAI = config.EmbedOpenAIConfig{APIKey: "k", BaseURL: "https://api.example.test/v1", Model: "configured"}
	for spec, want := range map[string]string{"openai": "configured", "openai:override": "override"} {
		p, err := NewEmbeddingProvider(cfg, spec)
		must.NoErr(t, err)
		if got := p.(*OpenAIProvider).model; got != want {
			t.Errorf("%s model = %q, want %q", spec, got, want)
		}
	}
}
