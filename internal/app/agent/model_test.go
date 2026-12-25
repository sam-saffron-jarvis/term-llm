package agent

import (
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func fastCfg() *config.Config {
	return &config.Config{DefaultProvider: "primary", Providers: map[string]config.ProviderConfig{
		"primary": {Model: "main", FastProvider: "small", FastModel: "quick"},
		"small":   {Model: "quick"},
	}}
}

func TestResolveModelOverride(t *testing.T) {
	p, m, ok, err := ResolveModelOverride(fastCfg(), " FAST ")
	if err != nil || !ok || p != "small" || m != "quick" {
		t.Fatalf("got %q %q %v %v", p, m, ok, err)
	}
	if _, m, ok, err := ResolveModelOverride(nil, " plain "); err != nil || ok || m != "plain" {
		t.Fatalf("plain: %q %v %v", m, ok, err)
	}
	if _, _, ok, err := ResolveModelOverride(nil, "fast"); !ok || err == nil {
		t.Fatal("nil config should error")
	}
	if _, _, _, err := ResolveModelOverride(&config.Config{}, "fast"); err == nil {
		t.Fatal("missing provider should error")
	}
	cfg := &config.Config{DefaultProvider: "x", Providers: map[string]config.ProviderConfig{"x": {Model: "m"}}}
	if _, _, _, err := ResolveModelOverride(cfg, "fast"); err == nil {
		t.Fatal("no fast model should error")
	}
}

func TestApplyModelOverrideFast(t *testing.T) {
	cfg := fastCfg()
	must.NoErr(t, ApplyModelOverride(cfg, "fast"))
	if cfg.DefaultProvider != "small" {
		t.Fatalf("provider = %q", cfg.DefaultProvider)
	}
}

func TestResolveModelOverrideUsesExplicitProviderTypeFallback(t *testing.T) {
	cfg := &config.Config{
		DefaultProvider: "custom-llm",
		Providers: map[string]config.ProviderConfig{
			"custom-llm": {Type: config.ProviderTypeAnthropic},
		},
	}

	provider, model, resolved, err := ResolveModelOverride(cfg, "fast")
	must.NoErr(t, err, "ResolveModelOverride")
	if !resolved {
		t.Fatalf("resolved = false, want true")
	}
	if provider != "custom-llm" || model != "claude-haiku-4-5" {
		t.Fatalf("provider/model = %q/%q, want custom-llm/claude-haiku-4-5", provider, model)
	}
}

func TestApplyModelOverrideAcceptsProviderModelFormat(t *testing.T) {
	cfg := &config.Config{
		DefaultProvider: "primary",
		Providers: map[string]config.ProviderConfig{
			"primary": {Type: config.ProviderTypeOpenAI, Model: "primary-model"},
			"remote":  {Type: config.ProviderTypeOpenAI},
		},
	}

	must.NoErr(t, ApplyModelOverride(cfg, "remote:requested-model"), "ApplyModelOverride")
	if cfg.DefaultProvider != "remote" {
		t.Fatalf("DefaultProvider = %q, want remote", cfg.DefaultProvider)
	}
	if got := cfg.Providers["remote"].Model; got != "requested-model" {
		t.Fatalf("remote model = %q, want requested-model", got)
	}
	if got := cfg.Providers["primary"].Model; got != "primary-model" {
		t.Fatalf("primary model = %q, want unchanged primary-model", got)
	}
}

func TestApplyModelOverridePreservesUnknownProviderColonModelName(t *testing.T) {
	cfg := &config.Config{
		DefaultProvider: "local",
		Providers: map[string]config.ProviderConfig{
			"local": {Type: config.ProviderTypeOllama, Model: "old-model"},
		},
	}

	must.NoErr(t, ApplyModelOverride(cfg, "tagged-model:7b"), "ApplyModelOverride")
	if cfg.DefaultProvider != "local" {
		t.Fatalf("DefaultProvider = %q, want local", cfg.DefaultProvider)
	}
	if got := cfg.Providers["local"].Model; got != "tagged-model:7b" {
		t.Fatalf("local model = %q, want tagged-model:7b", got)
	}
}
