package runtime

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestDefaultToolRegistryExaMCPSearchKeepsDefaultJinaReader(t *testing.T) {
	cfg := &config.Config{}
	cfg.Search.Provider = "exa_mcp"
	cfg.Search.FetchProvider = "jina"

	registry := DefaultToolRegistry(cfg)
	tool, ok := registry.Get(core.ReadURLToolName)
	if !ok {
		t.Fatalf("read_url tool not registered")
	}
	readURLTool, ok := tool.(*llm.ReadURLTool)
	if !ok {
		t.Fatalf("read_url tool is %T, want *llm.ReadURLTool", tool)
	}
	if readURLToolHasFetcher(readURLTool) {
		t.Fatalf("read_url unexpectedly has a custom fetcher; want default Jina reader")
	}
}

func TestDefaultToolRegistryCanUseExaMCPForFetch(t *testing.T) {
	cfg := &config.Config{}
	cfg.Search.Provider = "duckduckgo"
	cfg.Search.FetchProvider = "exa_mcp"

	registry := DefaultToolRegistry(cfg)
	tool, ok := registry.Get(core.ReadURLToolName)
	if !ok {
		t.Fatalf("read_url tool not registered")
	}
	readURLTool, ok := tool.(*llm.ReadURLTool)
	if !ok {
		t.Fatalf("read_url tool is %T, want *llm.ReadURLTool", tool)
	}
	if !readURLToolHasFetcher(readURLTool) {
		t.Fatalf("read_url does not have a custom fetcher; want Exa MCP fetcher")
	}
}

func TestDefaultToolRegistryCanDisableFetch(t *testing.T) {
	cfg := &config.Config{}
	cfg.Search.Provider = "duckduckgo"
	cfg.Search.FetchProvider = "none"

	registry := DefaultToolRegistry(cfg)
	if _, ok := registry.Get(core.ReadURLToolName); ok {
		t.Fatalf("read_url tool registered with fetch_provider none")
	}
}

func readURLToolHasFetcher(tool *llm.ReadURLTool) bool {
	v := reflect.ValueOf(tool).Elem().FieldByName("fetcher")
	return !v.IsNil()
}

func TestDefaultToolRegistrySearchFallbackOnlyForAbsentCredentials(t *testing.T) {
	t.Setenv("BRAVE_API_KEY", "")
	cfg := &config.Config{}
	cfg.Search.Provider = "brave"
	registry := DefaultToolRegistry(cfg)
	tool, ok := registry.Get("web_search")
	if !ok {
		t.Fatal("search tool absent")
	}
	// Match the existing reader wiring tests without issuing a real search.
	searcher := reflect.ValueOf(tool).Elem().FieldByName("searcher")
	if got := searcher.Elem().Type().String(); got != "*search.DuckDuckGoLite" {
		t.Fatalf("unconfigured searcher = %s", got)
	}
	cfg.Search.Brave.APIKey = "file://" + filepath.Join(t.TempDir(), "missing")
	registry = DefaultToolRegistry(cfg)
	tool, _ = registry.Get("web_search")
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"query":""}`)); err == nil || !strings.Contains(err.Error(), "search.brave.api_key") {
		t.Fatalf("configured credential failure must not fall back: %v", err)
	}
}

func TestNewEngineConfiguresStallGuardForFactoryProvider(t *testing.T) {
	cfg := &config.Config{StallGuard: config.StallGuardConfig{Provider: "not-configured", TimeoutMS: 2000, Threshold: 0.2, MaxNudges: 1, Shadow: true}}
	cfg.Search.Provider = "duckduckgo"
	cfg.Providers = map[string]config.ProviderConfig{
		"ollama": {Model: "fixture", ModelConfigs: []config.ProviderModelConfig{
			{ID: "fixture", StallGuard: &config.StallGuardOverride{Enabled: new(true), MaxNudges: new(2)}},
		}},
		"openai": {ModelConfigs: []config.ProviderModelConfig{
			{ID: "gpt-5.2", StallGuard: &config.StallGuardOverride{Enabled: new(true), MaxNudges: new(3)}},
		}},
	}
	provider, err := llm.NewProviderByName(cfg, "ollama", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	keyed, ok := provider.(core.ConfiguredProvider)
	if !ok || keyed.ConfiguredProviderKey() != "ollama" || provider.Name() == "ollama" {
		t.Fatalf("expected factory key separate from provider display name, got %q (%T)", provider.Name(), provider)
	}
	got := NewEngine(provider, cfg).StallGuard()
	if got.Gate != nil || got.Policy == nil || got.Policy(keyed.ConfiguredProviderKey(), "fixture").MaxNudges != 2 || got.Policy(keyed.ConfiguredProviderKey(), "other").MaxNudges != 0 {
		t.Fatal("missing per-model policy, or a gate was wired for an unknown classifier")
	}
	if !got.Policy("ollama", "fixture").Shadow {
		t.Error("lost shared shadow setting")
	}
	if got := got.Policy("openai", "gpt-5.2-high").MaxNudges; got != 3 {
		t.Fatalf("built-in effort variant missed its base model entry: max_nudges=%d", got)
	}
	if defaultOptions := NewEngine(provider, &config.Config{Search: cfg.Search}).StallGuard(); defaultOptions.Policy != nil || defaultOptions.Gate != nil {
		t.Fatal("stall guard enabled by default")
	}
}

func TestNewEngineStallGuardProxyPrivacyAndEffortVariants(t *testing.T) {
	const proxyToken = "runtime-stall-guard-token-0123456789"
	loadProxyCfg := func(t *testing.T, payload map[string]any, localYAML string) *config.Config {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/_proxy/client/v2/providers" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(payload)
		}))
		t.Cleanup(srv.Close)
		home := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", home)
		cfgDir := filepath.Join(home, "term-llm")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		yaml := "search:\n  provider: duckduckgo\nproxy:\n  url: " + srv.URL + "\n  token: " + proxyToken + "\n" + localYAML
		if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.LoadWithoutCredentials()
		if err != nil {
			t.Fatalf("LoadWithoutCredentials: %v", err)
		}
		return cfg
	}

	openaiProvider := map[string]any{
		"id":     "openai",
		"family": "inference",
		"routes": []map[string]any{{"name": "openai", "local_prefix": "/openai/", "profile": "openai"}},
		"config": map[string]any{
			"type": "openai",
			"stall_guard": map[string]any{
				"enabled":    true,
				"shadow":     true,
				"threshold":  0.35,
				"max_nudges": 2,
			},
			"models": []any{
				map[string]any{
					"id": "gpt-5.2",
					"stall_guard": map[string]any{
						"enabled":    true,
						"shadow":     false,
						"threshold":  0.5,
						"max_nudges": 2,
					},
				},
				map[string]any{
					"id": "gpt-5.2-high",
					"stall_guard": map[string]any{
						"enabled":    true,
						"shadow":     false,
						"threshold":  0.75,
						"max_nudges": 3,
					},
				},
				map[string]any{
					"id": "gpt-5.1",
					"stall_guard": map[string]any{
						"enabled":    true,
						"shadow":     false,
						"threshold":  0.4,
						"max_nudges": 2,
					},
				},
			},
		},
	}

	t.Run("mixed local and proxy engine isolates DeterministicOnly per stop", func(t *testing.T) {
		t.Setenv("TYPESAFE_API_KEY", "local-typesafe-key")
		cfg := loadProxyCfg(t, map[string]any{
			"revision":  1,
			"providers": []any{openaiProvider},
		}, `
  direct: [ollama]
providers:
  ollama:
    model: fixture
    stall_guard:
      enabled: true
      max_nudges: 1
`)
		provider, err := llm.NewProviderByName(cfg, "ollama", "fixture")
		if err != nil {
			t.Fatal(err)
		}
		got := NewEngine(provider, cfg).StallGuard()
		if got.Gate == nil || got.Policy == nil {
			t.Fatalf("expected shared gate and policy closure: gate=%v policy=%v", got.Gate != nil, got.Policy != nil)
		}
		// Local model keeps full classifier access.
		if p := got.Policy("ollama", "fixture"); p.MaxNudges != 1 || p.DeterministicOnly {
			t.Fatalf("local model policy = %+v, want MaxNudges=1 DeterministicOnly=false", p)
		}
		// Proxy model refuses local built-in key and sets DeterministicOnly.
		if p := got.Policy("openai", "gpt-5.2"); p.MaxNudges != 2 || p.Threshold != 0.5 || p.Shadow || !p.DeterministicOnly {
			t.Fatalf("proxy exact model policy = %+v", p)
		}
		// Explicit effort entry beats base model entry.
		if p := got.Policy("openai", "gpt-5.2-high"); p.MaxNudges != 3 || p.Threshold != 0.75 || !p.DeterministicOnly {
			t.Fatalf("proxy explicit effort policy = %+v", p)
		}
		// Built-in effort variant falls back to discovered base model entry.
		if p := got.Policy("openai", "gpt-5.1-high"); p.MaxNudges != 2 || p.Threshold != 0.4 || p.Shadow || !p.DeterministicOnly {
			t.Fatalf("proxy built-in effort fallback policy = %+v", p)
		}
		// Unlisted model inherits discovered provider shadow policy.
		if p := got.Policy("openai", "gpt-4o"); p.MaxNudges != 2 || p.Threshold != 0.35 || !p.Shadow || !p.DeterministicOnly {
			t.Fatalf("proxy unlisted model policy = %+v", p)
		}
	})

	t.Run("approved proxy default classifier clears DeterministicOnly", func(t *testing.T) {
		t.Setenv("TYPESAFE_API_KEY", "")
		cfg := loadProxyCfg(t, map[string]any{
			"revision": 2,
			"providers": []any{
				openaiProvider,
				map[string]any{
					"id":     "openai-decisions",
					"family": "classification",
					"routes": []map[string]any{{"name": "openai-decisions", "local_prefix": "/decisions/", "profile": "openai-decisions"}},
				},
			},
			"defaults": map[string]any{
				"classify": map[string]any{"provider": "openai-decisions", "route": "openai-decisions"},
			},
		}, "")
		provider, err := llm.NewProviderByName(cfg, "openai", "gpt-5.2")
		if err != nil {
			t.Fatal(err)
		}
		got := NewEngine(provider, cfg).StallGuard()
		if got.Gate == nil || got.Policy == nil {
			t.Fatalf("expected gate and policy for proxy-only enablement: gate=%v policy=%v", got.Gate != nil, got.Policy != nil)
		}
		if p := got.Policy("openai", "gpt-5.2"); p.MaxNudges != 2 || p.DeterministicOnly {
			t.Fatalf("approved proxy default policy = %+v, want DeterministicOnly=false", p)
		}
	})

	t.Run("explicit local stall_guard.provider clears DeterministicOnly", func(t *testing.T) {
		t.Setenv("TYPESAFE_API_KEY", "")
		cfg := loadProxyCfg(t, map[string]any{
			"revision":  3,
			"providers": []any{openaiProvider},
		}, `
stall_guard:
  provider: local-clf
classify:
  providers:
    local-clf:
      type: openai
      api_key: local-secret-key
`)
		provider, err := llm.NewProviderByName(cfg, "openai", "gpt-5.2")
		if err != nil {
			t.Fatal(err)
		}
		got := NewEngine(provider, cfg).StallGuard()
		if got.Gate == nil || got.Policy == nil {
			t.Fatalf("expected gate and policy: gate=%v policy=%v", got.Gate != nil, got.Policy != nil)
		}
		if p := got.Policy("openai", "gpt-5.2"); p.MaxNudges != 2 || p.DeterministicOnly {
			t.Fatalf("explicit stall_guard.provider policy = %+v, want DeterministicOnly=false", p)
		}
	})
}

// anthropic and anthropic-plan have the same type and display name.
func TestNewEngineAppliesPromptCacheKeepalive(t *testing.T) {
	cfg := &config.Config{
		PromptCacheKeepalive: &config.PromptCacheKeepalive{Enabled: new(true), MaxRequests: 5},
		Providers: map[string]config.ProviderConfig{
			"anthropic":      {Type: config.ProviderTypeAnthropic, ResolvedAPIKey: "test-key"},
			"anthropic-plan": {Type: config.ProviderTypeAnthropic, ResolvedAPIKey: "test-key", PromptCacheKeepalive: &config.PromptCacheKeepalive{Enabled: new(false)}},
		},
	}
	for name, want := range map[string]bool{"anthropic": true, "anthropic-plan": false} {
		provider, err := llm.NewProviderByName(cfg, name, "claude-opus-5-6")
		if err != nil {
			t.Fatal(err)
		}
		keyed, ok := provider.(core.ConfiguredProvider)
		if !ok {
			t.Fatalf("%s: %T doesn't know its key", name, provider)
		}
		got := NewEngine(provider, cfg).CacheKeepalive()(keyed.ConfiguredProviderKey())
		if got.Enabled == nil || *got.Enabled != want || got.MaxRequests != 5 {
			t.Errorf("%s (key %q): settings = %+v, want enabled = %v", name, keyed.ConfiguredProviderKey(), got, want)
		}
	}
}
