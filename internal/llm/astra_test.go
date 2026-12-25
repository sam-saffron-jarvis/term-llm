package llm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/appdata"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	rp "github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestAstraModelProfiles(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	for provider, limit := range map[string]int{"chatgpt": 272000, "openai": 922000} {
		if got := InputLimitForProviderModel(provider, rp.Astra63); got != limit {
			t.Fatalf("%s: %d", provider, got)
		}
		for _, model := range []string{rp.Astra63, rp.Astra63 + "-high"} {
			if !SupportsPersistentReasoning(provider, model) {
				t.Errorf("%s should support Persistent for %s", provider, model)
			}
		}
		for _, model := range []string{rp.Astra63 + "-not-an-effort", "gpt-6.2-astra"} {
			if SupportsPersistentReasoning(provider, model) {
				t.Errorf("%s should not support Persistent for %s", provider, model)
			}
		}
		if provider == "chatgpt" && !SupportsPersistentReasoning(provider, rp.Astra63+"-high-fast") {
			t.Error("ChatGPT fast suffix should preserve Persistent model identity")
		}
		if SupportsReasoningMode(provider, rp.Astra63) {
			t.Fatalf("%s unexpectedly supports reasoning.mode", provider)
		}
		if base, effort := BaseModelAndEffortForProvider(provider, rp.Astra63+"-persistent"); base == rp.Astra63 || effort != "" {
			t.Fatal("persistent must not be an effort suffix")
		}
		cfg := &config.Config{Providers: map[string]config.ProviderConfig{provider: {AllowedModels: []string{rp.Astra63}}}}
		models := DiscoveryModelCatalog(cfg, provider, []core.ModelInfo{rp.OpenAIAstra63()})
		if len(models) != 1 || !slices.Equal(models[0].ReasoningModes, []string{"persistent"}) || len(models[0].ReasoningEfforts) != 5 {
			t.Fatalf("lost modes: %+v", models)
		}
	}
	if SupportsPersistentReasoning("openai_compatible", rp.Astra63) || OutputLimitForModel(rp.Astra63) != 128000 {
		t.Fatal("wrong supported model or output limit")
	}
}

func TestSupportsPersistentReasoningWithCachedChatGPTModelWithoutEffortFacts(t *testing.T) {
	dataHome := t.TempDir()
	configHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	type cachedModels struct {
		FetchedAt     time.Time        `json:"fetched_at"`
		ClientVersion string           `json:"client_version"`
		Models        []core.ModelInfo `json:"models"`
	}
	dataDir, err := appdata.GetDataDir()
	must.NoErr(t, err)
	must.NoErr(t, os.MkdirAll(dataDir, 0o755))
	for _, fetchedAt := range []time.Time{time.Now(), time.Now().Add(-48 * time.Hour)} {
		cache, err := json.Marshal(cachedModels{
			FetchedAt:     fetchedAt,
			ClientVersion: rp.ChatGPTModelsClientVersion,
			Models:        []core.ModelInfo{{ID: rp.Astra63}},
		})
		must.NoErr(t, err)
		must.NoErr(t, os.WriteFile(filepath.Join(dataDir, "chatgpt_models_cache_v2.json"), cache, 0o600))
		if !SupportsPersistentReasoning("chatgpt", rp.Astra63+"-low") {
			t.Fatalf("Persistent eligibility should not depend on cached effort metadata (fetched %s)", fetchedAt)
		}
	}
}

func TestAstraPersistentRequiresBaseGrant(t *testing.T) {
	for _, allowed := range []string{rp.Astra63, rp.Astra63 + "-low"} {
		cfg := &config.Config{Providers: map[string]config.ProviderConfig{"openai": {Model: rp.Astra63 + "-low", AllowedModels: []string{allowed}}}}
		p := wrapWithProviderModelPolicy(cfg, "openai", "", rp.NewOpenAIProviderWithOptions("test", rp.Astra63+"-low", rp.OpenAIProviderOptions{}), DefaultRetryConfig()).(*RetryProvider)
		must.NoErr(t, p.checkModel(&core.Request{}))
		if err := p.checkModel(&core.Request{Persistent: core.NewPersistentTurn()}); (err == nil) != (allowed == rp.Astra63) {
			t.Fatalf("allowlist %s: %v", allowed, err)
		}
	}
}
