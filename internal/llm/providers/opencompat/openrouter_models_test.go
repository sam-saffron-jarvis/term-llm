package opencompat

import (
	"testing"

	"github.com/term-llm/term-llm/internal/cache"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestOpenRouterModelInfoCachePreservesInputLimit(t *testing.T) {
	cacheHome := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheHome)

	must.NoErr(t, cache.WriteModelInfoCache(openRouterCacheKey, ModelInfosToCache([]ModelInfo{{
		ID:          "vendor/model",
		DisplayName: "Vendor Model",
		InputLimit:  131072,
		InputPrice:  1.25,
		OutputPrice: 2.5,
	}})), "WriteModelInfoCache")

	cached, err := cache.ReadModelCache(openRouterCacheKey)
	must.NoErr(t, err, "ReadModelCache")
	models := ModelInfosFromCache(cached)
	if len(models) != 1 {
		t.Fatalf("models len = %d, want 1", len(models))
	}
	if models[0].ID != "vendor/model" || models[0].InputLimit != 131072 {
		t.Fatalf("cached model = %+v, want id and input limit preserved", models[0])
	}
	if got := openRouterCachedInputLimit("vendor/model"); got != 131072 {
		t.Fatalf("openRouterCachedInputLimit = %d, want 131072", got)
	}
}

func TestModelInfosFromCacheReadsIDOnlyCaches(t *testing.T) {
	got := ModelInfosFromCache(&cache.ModelCache{Models: []string{"stale-model", "", "other"}})
	if len(got) != 2 || got[0].ID != "stale-model" || got[1].ID != "other" {
		t.Fatalf("ModelInfosFromCache = %+v, want the two named models", got)
	}
}
