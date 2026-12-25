package opencompat

import (
	"sort"
	"strings"

	"github.com/term-llm/term-llm/internal/cache"
)

const veniceCacheKey = "venice"

func RefreshVeniceCacheSync(models []ModelInfo) {
	if len(models) == 0 {
		return
	}
	modelInfos := make([]ModelInfo, 0, len(models))
	for _, m := range models {
		if strings.TrimSpace(m.ID) != "" {
			modelInfos = append(modelInfos, m)
		}
	}
	sort.Slice(modelInfos, func(i, j int) bool { return modelInfos[i].ID < modelInfos[j].ID })
	_ = cache.WriteModelInfoCache(veniceCacheKey, ModelInfosToCache(modelInfos))
}

func veniceCachedInputLimit(model string) int {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return 0
	}
	cached, err := cache.ReadModelCache(veniceCacheKey)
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
