package config

import (
	"strings"

	"github.com/term-llm/term-llm/internal/proxyprofile"
)

// proxyStallGuardSnapshot holds runtime-only stall guard policy discovered from
// the credential proxy. It stays separate from exported local StallGuardOverride
// fields so discovered defaults never look like local consent or serialize to disk.
type proxyStallGuardSnapshot struct {
	provider    *StallGuardOverride
	models      []ProviderModelConfig
	localModels bool
}

func mergeDiscoveredStallGuard(pc *ProviderConfig, discovered proxyprofile.ClientProviderConfig, hasLocalModels bool) {
	if pc == nil || localProviderStallGuardDisabled(pc.StallGuard) {
		return
	}
	providerOverride := stallGuardOverrideFromProxy(discovered.StallGuard)
	hasModelGuard := false
	for _, entry := range discovered.Models {
		if !entry.StallGuard.IsZero() {
			hasModelGuard = true
			break
		}
	}
	if providerOverride == nil && !hasModelGuard {
		return
	}
	var models []ProviderModelConfig
	if hasModelGuard {
		models = make([]ProviderModelConfig, 0, len(discovered.Models))
		for _, entry := range discovered.Models {
			id := strings.TrimSpace(entry.ID)
			alias := strings.TrimSpace(entry.Alias)
			if hasLocalModels {
				// Local models replace remote aliases; match only by upstream ID.
				if id == "" {
					continue
				}
				alias = ""
			} else if id == "" && alias == "" {
				continue
			}
			models = append(models, ProviderModelConfig{
				ID:               id,
				Alias:            alias,
				ReasoningEfforts: append([]string(nil), entry.ReasoningEfforts...),
				StallGuard:       stallGuardOverrideFromProxy(entry.StallGuard),
			})
		}
	}
	var sg StallGuardOverride
	if pc.StallGuard != nil {
		sg = *pc.StallGuard
	}
	sg.proxy = &proxyStallGuardSnapshot{
		provider:    providerOverride,
		models:      models,
		localModels: hasLocalModels,
	}
	pc.StallGuard = &sg
}

func stallGuardOverrideFromProxy(g *proxyprofile.ClientStallGuard) *StallGuardOverride {
	if g.IsZero() {
		return nil
	}
	out := &StallGuardOverride{}
	if g.Enabled != nil {
		v := *g.Enabled
		out.Enabled = &v
	}
	if g.Shadow != nil {
		v := *g.Shadow
		out.Shadow = &v
	}
	if g.Threshold != nil {
		v := *g.Threshold
		out.Threshold = &v
	}
	if g.MaxNudges != nil {
		v := *g.MaxNudges
		out.MaxNudges = &v
	}
	return out
}

func localProviderStallGuardDisabled(o *StallGuardOverride) bool {
	return o != nil && o.Enabled != nil && !*o.Enabled
}

func proxyStallGuardForProvider(pc ProviderConfig) *proxyStallGuardSnapshot {
	if pc.StallGuard == nil || localProviderStallGuardDisabled(pc.StallGuard) {
		return nil
	}
	return pc.StallGuard.proxy
}

func matchModelConfig(entries []ProviderModelConfig, modelName string) (ProviderModelConfig, string, bool) {
	modelName = strings.TrimSpace(modelName)
	if modelName == "" || len(entries) == 0 {
		return ProviderModelConfig{}, "", false
	}
	for _, entry := range entries {
		if providerModelConfigMatchesExact(entry, modelName) {
			return entry, "", true
		}
	}
	for _, entry := range entries {
		if effort := providerModelConfigMatchedEffort(entry, modelName); effort != "" {
			return entry, effort, true
		}
	}
	return ProviderModelConfig{}, "", false
}

func matchDiscoveredStallGuardModel(
	snap *proxyStallGuardSnapshot,
	effectiveModel, fallbackModel string,
	localEntry ProviderModelConfig,
	localEffort string,
	localOK, localMatchedFallback bool,
) (ProviderModelConfig, bool) {
	if snap == nil || len(snap.models) == 0 {
		return ProviderModelConfig{}, false
	}
	tryMatch := func(candidates ...string) (ProviderModelConfig, bool) {
		for _, candidate := range candidates {
			if candidate == "" {
				continue
			}
			if entry, _, ok := matchModelConfig(snap.models, candidate); ok {
				return entry, true
			}
		}
		return ProviderModelConfig{}, false
	}
	if !snap.localModels {
		if fallbackModel != "" && fallbackModel != effectiveModel {
			return tryMatch(effectiveModel, fallbackModel)
		}
		return tryMatch(effectiveModel)
	}
	if localOK {
		if baseID := strings.TrimSpace(localEntry.ID); baseID != "" {
			if !localMatchedFallback {
				if localEffort != "" {
					return tryMatch(baseID+"-"+localEffort, baseID)
				}
				return tryMatch(baseID)
			}
			if fallbackModel != "" && strings.HasPrefix(effectiveModel, fallbackModel+"-") {
				if builtInEffort := strings.TrimPrefix(effectiveModel, fallbackModel+"-"); builtInEffort != "" {
					return tryMatch(baseID+"-"+builtInEffort, baseID)
				}
			}
			return tryMatch(baseID)
		}
	}
	if fallbackModel != "" && fallbackModel != effectiveModel {
		return tryMatch(effectiveModel, fallbackModel)
	}
	return tryMatch(effectiveModel)
}

// resolveStallGuardPolicy resolves each field independently: local model, local
// provider, discovered model, discovered provider, then the shared block (filled
// with defaults at load). Unlisted models inherit the provider policy.
func resolveStallGuardPolicy(cfg *Config, provider, model, fallbackModel string) StallGuardPolicy {
	if cfg == nil {
		return StallGuardPolicy{}
	}
	policy := StallGuardPolicy{
		Shadow:    cfg.StallGuard.Shadow,
		Threshold: cfg.StallGuard.Threshold,
		MaxNudges: cfg.StallGuard.MaxNudges,
	}
	provider = strings.TrimSpace(provider)
	pc, ok := cfg.Providers[provider]
	if !ok {
		return policy
	}
	effectiveModel := strings.TrimSpace(model)
	if effectiveModel == "" {
		effectiveModel = strings.TrimSpace(pc.Model)
	}
	fallbackModel = strings.TrimSpace(fallbackModel)

	localEntry, localEffort, localOK := matchModelConfig(pc.ModelConfigs, effectiveModel)
	localMatchedFallback := false
	if !localOK && fallbackModel != "" && fallbackModel != effectiveModel {
		localEntry, localEffort, localOK = matchModelConfig(pc.ModelConfigs, fallbackModel)
		localMatchedFallback = localOK
	}

	if snap := proxyStallGuardForProvider(pc); snap != nil {
		policy.apply(snap.provider, true)
		if proxyEntry, ok := matchDiscoveredStallGuardModel(
			snap, effectiveModel, fallbackModel,
			localEntry, localEffort, localOK, localMatchedFallback,
		); ok {
			policy.apply(proxyEntry.StallGuard, true)
		}
	}

	policy.apply(pc.StallGuard, false)
	if localOK {
		policy.apply(localEntry.StallGuard, false)
	}
	return policy
}

// StallGuardForProviderModelWithBase resolves the stall guard policy for a
// provider and model, falling back to baseModel when a built-in effort variant
// has no exact or declared-effort entry.
func StallGuardForProviderModelWithBase(cfg *Config, provider, model, baseModel string) StallGuardPolicy {
	return resolveStallGuardPolicy(cfg, provider, model, baseModel)
}

// StallGuardClassifierAllowedForProxy reports whether a proxy-enabled stall
// guard policy may send stop excerpts to the configured classifier.
// Excerpts may go only to the approved and bound proxy defaults.classify route
// from the same discovery response, or to an explicitly configured local
// stall_guard.provider whose normal resolution succeeds without falling back
// past a missing or revoked managed grant.
func (c *Config) StallGuardClassifierAllowedForProxy() bool {
	if c == nil {
		return false
	}
	if explicit := strings.TrimSpace(c.StallGuard.Provider); explicit != "" {
		p, err := c.Classify.ResolveProvider(explicit)
		if err != nil {
			return false
		}
		if _, _, managed, connErr := p.ProxyConnection(); managed && connErr != nil {
			return false
		}
		return p.CredentialsConfigured()
	}
	def := c.Classify.proxyDefault
	if def.selector == "" || def.provider == "" || def.route == "" {
		return false
	}
	if strings.TrimSpace(c.Classify.DefaultProvider) != def.selector {
		return false
	}
	p, err := c.Classify.ResolveProvider("")
	if err != nil {
		return false
	}
	endpoint, token, managed, connErr := p.ProxyConnection()
	if !managed || connErr != nil || endpoint == "" || token == "" {
		return false
	}
	return p.proxyBinding.provider == def.provider &&
		p.proxyBinding.route == def.route &&
		endpoint == def.endpoint &&
		token == def.token
}
