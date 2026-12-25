package llm

import (
	"context"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/agyacp"
	rp "github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
)

// nativeAudioInputModels is the central extensible allowlist of provider types
// and base executing models eligible for automatic native audio handover.
var nativeAudioInputModels = map[string][]string{
	"chatgpt": {rp.Astra63},
	"openai":  {rp.Astra63},
	"agy-bin": agyacp.NativeAudioModels(),
}

// SupportsNativeAudioInput reports whether provider+model is on the central
// allowlist of audio-capable executing models.
func SupportsNativeAudioInput(provider, model string) bool {
	return SupportsNativeAudioInputForConfig(nil, provider, model)
}

// SupportsNativeAudioInputForConfig resolves configured provider types and
// model aliases before checking the central native-audio allowlist.
func SupportsNativeAudioInputForConfig(cfg *config.Config, provider, model string) bool {
	provider = strings.TrimSpace(provider)
	model = strings.TrimSpace(model)
	if provider == "" || model == "" {
		return false
	}
	providerType := resolveNativeAudioProviderType(cfg, provider)
	allowed := nativeAudioInputModels[providerType]
	if len(allowed) == 0 {
		return false
	}
	if cfg != nil {
		if upstream := strings.TrimSpace(config.UpstreamModelForProviderModel(cfg, provider, model)); upstream != "" {
			model = upstream
		}
	}
	if providerType == "agy-bin" {
		return agyacp.IsNativeAudioModel(model)
	}
	if providerType == "chatgpt" {
		model = strings.TrimSuffix(model, "-fast")
	}
	base, _ := BaseModelAndEffortForProvider(providerType, model)
	return slices.Contains(allowed, base)
}

// NativeAudioInputModelsForConfig returns the sorted list of model IDs (and
// configured model aliases) on the central native-audio allowlist for provider.
func NativeAudioInputModelsForConfig(cfg *config.Config, provider string) []string {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		return nil
	}
	providerType := resolveNativeAudioProviderType(cfg, provider)
	allowed := nativeAudioInputModels[providerType]
	if len(allowed) == 0 {
		return nil
	}
	out := slices.Clone(allowed)
	if cfg != nil {
		if pc, ok := cfg.Providers[provider]; ok {
			for _, mc := range pc.ModelConfigs {
				alias := strings.TrimSpace(mc.Alias)
				if alias == "" || slices.Contains(out, alias) {
					continue
				}
				upstream := strings.TrimSpace(mc.ID)
				if upstream == "" {
					upstream = alias
				}
				if SupportsNativeAudioInputForConfig(cfg, provider, upstream) {
					out = append(out, alias)
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

// ProviderSupportsNativeAudioInput verifies both the central allowlist and,
// when provider implements core.NativeAudioInputSupport, the active endpoint
// or account capabilities for the actual executing model.
func ProviderSupportsNativeAudioInput(ctx context.Context, cfg *config.Config, providerName, model string, provider core.Provider) bool {
	if !SupportsNativeAudioInputForConfig(cfg, providerName, model) {
		return false
	}
	inner := unwrapAudioCapabilityProvider(provider)
	if checker, ok := inner.(core.NativeAudioInputSupport); ok {
		if cfg != nil {
			if upstream := config.UpstreamModelForProviderModel(cfg, providerName, model); upstream != "" {
				model = upstream
			}
		}
		return checker.SupportsNativeAudioInput(ctx, model)
	}
	return resolveNativeAudioProviderType(cfg, providerName) != "agy-bin"
}

func resolveNativeAudioProviderType(cfg *config.Config, provider string) string {
	if cfg != nil {
		if pc, ok := cfg.Providers[provider]; ok {
			return strings.ToLower(string(config.InferProviderType(provider, pc.Type)))
		}
	}
	return resolveProviderType(strings.ToLower(provider))
}

func unwrapAudioCapabilityProvider(provider core.Provider) core.Provider {
	for provider != nil {
		retry, ok := provider.(*RetryProvider)
		if !ok {
			return provider
		}
		provider = retry.inner
	}
	return nil
}
