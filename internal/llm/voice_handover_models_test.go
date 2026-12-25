package llm

import (
	"context"
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	rp "github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
)

type stubAudioSupportProvider struct {
	core.Provider
	supported bool
}

func (p *stubAudioSupportProvider) SupportsNativeAudioInput(context.Context, string) bool {
	return p.supported
}

func TestSupportsNativeAudioInputAllowlist(t *testing.T) {
	cfg := &config.Config{
		DefaultProvider: "work-openai",
		Providers: map[string]config.ProviderConfig{
			"work-openai": {
				Type:  config.ProviderTypeOpenAI,
				Model: "astra-alias",
				ModelConfigs: []config.ProviderModelConfig{
					{ID: rp.Astra63, Alias: "astra-alias"},
					{ID: "gpt-5.4", Alias: "non-audio"},
				},
			},
		},
	}

	cases := []struct {
		provider string
		model    string
		want     bool
	}{
		{"openai", rp.Astra63, true},
		{"openai", rp.Astra63 + "-high", true},
		{"chatgpt", rp.Astra63, true},
		{"chatgpt", rp.Astra63 + "-fast", true},
		{"work-openai", "astra-alias", true},
		{"work-openai", "non-audio", false},
		{"openai", "gpt-5.4", false},
		{"anthropic", "claude-5.6-sonnet", false},
		{"gemini", "gemini-2.5-pro", false},
		{"", rp.Astra63, false},
		{"openai", "", false},
	}
	for _, tc := range cases {
		if got := SupportsNativeAudioInputForConfig(cfg, tc.provider, tc.model); got != tc.want {
			t.Errorf("SupportsNativeAudioInputForConfig(%q, %q) = %v, want %v", tc.provider, tc.model, got, tc.want)
		}
	}

	models := NativeAudioInputModelsForConfig(cfg, "work-openai")
	if !slices.Contains(models, rp.Astra63) || !slices.Contains(models, "astra-alias") || slices.Contains(models, "non-audio") {
		t.Fatalf("NativeAudioInputModelsForConfig(work-openai) = %v", models)
	}
}

func TestProviderSupportsNativeAudioInputHonorsProviderCapability(t *testing.T) {
	denied := &RetryProvider{inner: &stubAudioSupportProvider{supported: false}}
	if ProviderSupportsNativeAudioInput(context.Background(), nil, "chatgpt", rp.Astra63, denied) {
		t.Fatal("expected provider capability false to deny audio handover")
	}

	allowed := &RetryProvider{inner: &stubAudioSupportProvider{supported: true}}
	if !ProviderSupportsNativeAudioInput(context.Background(), nil, "chatgpt", rp.Astra63, allowed) {
		t.Fatal("expected provider capability true to allow audio handover")
	}

	if ProviderSupportsNativeAudioInput(context.Background(), nil, "openai", "gpt-5.4", allowed) {
		t.Fatal("allowlist must reject non-allowlisted model even if provider reports true")
	}
}
