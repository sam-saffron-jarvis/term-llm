package opencompat

import (
	"strings"

	"github.com/term-llm/term-llm/internal/cache"
)

const openRouterCacheKey = "openrouter"

func ModelInfosFromCache(cached *cache.ModelCache) []ModelInfo {
	if cached == nil {
		return nil
	}
	if len(cached.ModelInfos) > 0 {
		models := make([]ModelInfo, 0, len(cached.ModelInfos))
		for _, m := range cached.ModelInfos {
			if m.ID == "" {
				continue
			}
			models = append(models, ModelInfo{
				ID:                m.ID,
				DisplayName:       m.DisplayName,
				Created:           m.Created,
				OwnedBy:           m.OwnedBy,
				InputLimit:        m.InputLimit,
				OutputLimit:       m.OutputLimit,
				ConfiguredContext: m.ConfiguredContext,
				InputPrice:        m.InputPrice,
				OutputPrice:       m.OutputPrice,
				ReasoningEfforts:  cloneEfforts(m.ReasoningEfforts),
				ReasoningModes:    cloneEfforts(m.ReasoningModes),

				InputModalities:          cloneEfforts(m.InputModalities),
				PersistentBudgetSeconds:  m.PersistentBudgetSeconds,
				PersistentRefreshSeconds: m.PersistentRefreshSeconds,
			})
		}
		return models
	}
	models := make([]ModelInfo, 0, len(cached.Models))
	for _, id := range cached.Models {
		if id != "" {
			models = append(models, ModelInfo{ID: id})
		}
	}
	return models
}

func ModelInfosToCache(models []ModelInfo) []cache.CachedModel {
	cached := make([]cache.CachedModel, 0, len(models))
	for _, m := range models {
		if m.ID == "" {
			continue
		}
		cached = append(cached, cache.CachedModel{
			ID:                m.ID,
			DisplayName:       m.DisplayName,
			Created:           m.Created,
			OwnedBy:           m.OwnedBy,
			InputLimit:        m.InputLimit,
			OutputLimit:       m.OutputLimit,
			ConfiguredContext: m.ConfiguredContext,
			InputPrice:        m.InputPrice,
			OutputPrice:       m.OutputPrice,
			ReasoningEfforts:  cloneEfforts(m.ReasoningEfforts),
			ReasoningModes:    cloneEfforts(m.ReasoningModes),

			InputModalities:          cloneEfforts(m.InputModalities),
			PersistentBudgetSeconds:  m.PersistentBudgetSeconds,
			PersistentRefreshSeconds: m.PersistentRefreshSeconds,
		})
	}
	return cached
}

func openRouterCachedInputLimit(model string) int {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return 0
	}
	cached, err := cache.ReadModelCache(openRouterCacheKey)
	if err != nil || cached == nil {
		return 0
	}
	for _, m := range cached.ModelInfos {
		if strings.ToLower(strings.TrimSpace(m.ID)) == model {
			return m.InputLimit
		}
	}
	return 0
}
