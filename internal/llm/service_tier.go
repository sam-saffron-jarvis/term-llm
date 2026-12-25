package llm

import (
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	rp "github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
)

const (
	// ServiceTierFast is Codex/ChatGPT's API value for user-facing "fast" mode.
	ServiceTierFast = core.ServiceTierFast
	// ServiceTierFastAlias is the legacy/user-facing alias accepted in config and requests.
	ServiceTierFastAlias = core.ServiceTierFastAlias
	// ServiceTierUltrafast is the API value for the Ultrafast tier.
	ServiceTierUltrafast = core.ServiceTierUltrafast
)

// NormalizeServiceTier maps user-facing aliases to API values. Unknown values are
// returned trimmed so future service tiers can pass through when supported.
func NormalizeServiceTier(value string) string { return core.NormalizeServiceTier(value) }

// ModelSupportsFast reports whether model metadata advertises fast mode.
func ModelSupportsFast(model core.ModelInfo) bool {
	return core.ModelSupportsSpeedTier(model, ServiceTierFast)
}

// ModelSpeedTiers returns the model's advertised speed tiers in display order.
func ModelSpeedTiers(model core.ModelInfo) []core.ModelServiceTier {
	return core.ModelSpeedTiers(model)
}

// ResolveModelServiceTier steps a known speed tier down to the model's supported tier.
func ResolveModelServiceTier(model core.ModelInfo, tier string) string {
	return core.ResolveModelServiceTier(model, tier)
}

// SplitStoredSpeedModel recognizes legacy ChatGPT speed aliases without
// applying ChatGPT suffix rules to other providers. Live turns should use the
// provider's recorded selection instead; today's catalog isn't historical proof.
func SplitStoredSpeedModel(provider, model string) (base, effort, tier string) {
	key, _, _ := strings.Cut(strings.TrimSpace(provider), " (") // legacy display name
	if resolveProviderType(strings.ToLower(key)) != "chatgpt" ||
		(!strings.HasSuffix(model, "-fast") && !strings.HasSuffix(model, "-ultrafast")) {
		return model, "", ""
	}
	catalog, _, _ := rp.CachedChatGPTModels()
	if candidate, tier := rp.ChatGPTCatalogModelServiceTier(catalog, model); tier != "" {
		base, effort, _, _ = rp.SplitCatalogModelEffort(catalog, candidate)
		return base, effort, tier
	}
	if slices.ContainsFunc(catalog, func(info core.ModelInfo) bool { return info.ID == model }) {
		return model, "", ""
	}
	// Use a known historical alias even if today's catalog no longer lists it.
	legacy := []core.ModelInfo{{ID: "gpt-6.2-sol", ReasoningEfforts: []string{"low", "medium", "high"}, AdditionalSpeedTiers: []string{ServiceTierFast, ServiceTierUltrafast}}}
	candidate, tier := rp.ChatGPTCatalogModelServiceTier(legacy, model)
	if tier == "" {
		return model, "", ""
	}
	base, effort, _, _ = rp.SplitCatalogModelEffort(legacy, candidate)
	return base, effort, tier
}
