package llm

import (
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/clibin"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestClaudeBinScopedDiscoveryDoesNotUseLocalCatalog(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("TERM_LLM_CLAUDE_PROXY_ROOT", "")
	clibin.RefreshClaudeBinCacheSync([]core.ModelInfo{{ID: "claude-account-only", ReasoningEfforts: []string{"high"}}})
	root := "https://claude-discovery.example.test/shared"
	must.NoErr(t, proxyclient.Register([]proxyclient.Binding{{Root: root, Kind: "claude-bin", Token: "scoped-catalog-test"}}))
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"claude-bin": {Type: config.ProviderTypeClaudeBin, Model: "sonnet"},
		"shared":     {Type: config.ProviderTypeClaudeBin, Model: "claude-pinned", BaseURL: root, ProxyBinding: root},
	}}
	if ids := ModelIDsForConfiguredProvider(cfg, "claude-bin"); !slices.Contains(ids, "claude-account-only") {
		t.Fatalf("local Claude discovery lost its own cache: %v", ids)
	}
	if ids := ModelIDsForConfiguredProvider(cfg, "shared"); slices.Contains(ids, "claude-account-only") || !slices.Contains(ids, "opus") || !slices.Contains(ids, "claude-pinned") {
		t.Fatalf("cold scoped picker should show Claude aliases, not local models: %v", ids)
	}
	if ids := GetProviderCompletions("shared:claude-account", false, cfg); len(ids) != 0 {
		t.Fatalf("scoped completion leaked local model: %v", ids)
	}
	if models := LocalDiscoveryModels(cfg, "shared"); slices.ContainsFunc(models, func(m core.ModelInfo) bool { return m.ID == "claude-account-only" }) {
		t.Fatalf("scoped mentions leaked local model: %v", models)
	}
	if ids := ExpandProviderModelIDsForDiscovery(cfg, "shared", []string{"claude-account-only"}); !slices.Equal(ids, []string{"claude-account-only"}) {
		t.Fatalf("explicitly pinned model inherited another account's efforts: %v", ids)
	}
}
