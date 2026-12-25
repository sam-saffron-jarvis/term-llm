package usage

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/modelsdev"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

const modelsDevFixture = `{
  "agentrouter": {"models": {
    "claude-opus-5": {"cost": {"input": 5, "output": 25}}
  }},
  "anthropic": {"models": {
    "claude-opus-5": {"cost": {"input": 5, "output": 25, "cache_read": 0.5, "cache_write": 6.25}}
  }},
  "openai": {"models": {
    "gpt-5.6-sol": {"cost": {"input": 4, "output": 20, "cache_read": 0.4, "cache_write": 5,
      "tiers": [{"input": 8, "output": 30, "cache_read": 0.8, "cache_write": 10, "tier": {"size": 272000, "type": "context"}}]}}
  }},
  "some-reseller": {"models": {
    "claude-opus-5": {"cost": {"input": 50, "output": 250}},
    "free-model": {"cost": {"input": 0, "output": 0}},
    "unpriced-model": {}
  }}
}`

func newDirectoryFetcher(t *testing.T, body string) *PricingFetcher {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	previousURL := modelsDevURL
	modelsDevURL = server.URL
	t.Cleanup(func() { modelsDevURL = previousURL })
	previousStore := modelsDevStore
	modelsDevStore = &modelsDevPricing{}
	t.Cleanup(func() { modelsDevStore = previousStore })

	fetcher := NewPricingFetcher()
	fetcher.cacheDir = t.TempDir()
	return fetcher
}

// The refreshed directory is the source of truth: a rate published after this
// binary was built beats the table compiled into it.
func TestModelsDevDirectoryOverridesBundledPricing(t *testing.T) {
	fetcher := newDirectoryFetcher(t, modelsDevFixture)
	must.NoErr(t, fetcher.RefreshModelsDevPricing(context.Background()), "RefreshModelsDevPricing() error")

	pricing, err := fetcher.GetPricingLocal("gpt-5.6-sol-max")
	must.NoErr(t, err, "GetPricingLocal() error")
	// Effort suffixes resolve, and a context tier reprices the whole request.
	if pricing.InputCostPerToken != 4.0/1_000_000 || pricing.OutputCostPerToken != 20.0/1_000_000 {
		t.Fatalf("directory rates = %+v", pricing)
	}
	if !pricing.WholeRequestTier || pricing.TieredThreshold != 272_000 ||
		pricing.InputCostPerTokenAbove200k != 8.0/1_000_000 {
		t.Fatalf("directory tier = %+v", pricing)
	}

	// A reseller listing the same model must not claim the bare name.
	cost, err := fetcher.CalculateCostLocal(UsageEntry{Model: "claude-opus-5", InputTokens: 1_000_000})
	must.NoErr(t, err, "CalculateCostLocal() error")
	if math.Abs(cost-5) > 1e-9 {
		t.Fatalf("cost = %v, want the first-party $5", cost)
	}

	// Models with no rates stay unpriced rather than free.
	if _, err := fetcher.GetPricingLocal("unpriced-model"); err == nil {
		t.Fatal("a model with no cost block must not resolve")
	}
	if _, err := fetcher.GetPricingLocal("free-model"); err == nil {
		t.Fatal("a model with zero rates must not resolve")
	}
}

// Rendering a cost must never wait on the network, and a fresh cache must not
// be refetched.
func TestModelsDevRefreshHonoursCacheAndStaysOffline(t *testing.T) {
	fetcher := newDirectoryFetcher(t, modelsDevFixture)
	cacheFile := filepath.Join(fetcher.cacheDir, modelsdev.CacheFile)
	cached, err := json.Marshal(map[string]any{
		"version": 1, "fetched_at": time.Now().UTC(),
		"catalog": map[string]any{"test": map[string]any{"models": map[string]any{
			"cached-model": map[string]any{"cost": map[string]any{"input": 1, "output": 2}},
		}}},
	})
	must.NoErr(t, err)
	must.NoErr(t, os.WriteFile(cacheFile, cached, 0o644))
	must.NoErr(t, fetcher.RefreshModelsDevPricing(context.Background()), "RefreshModelsDevPricing() error")
	// The fresh cache was kept, not replaced by the server fixture.
	pricing, err := fetcher.GetPricingLocal("cached-model")
	if err != nil || pricing.InputCostPerToken != 1e-06 {
		t.Fatalf("cached directory not used: %+v err=%v", pricing, err)
	}

	// Once it ages out, the directory is refetched.
	var envelope map[string]json.RawMessage
	must.NoErr(t, json.Unmarshal(cached, &envelope))
	envelope["fetched_at"], _ = json.Marshal(time.Now().Add(-modelsdev.TTL - time.Minute))
	stale, _ := json.Marshal(envelope)
	must.NoErr(t, os.WriteFile(cacheFile, stale, 0o644))
	must.NoErr(t, fetcher.RefreshModelsDevPricing(context.Background()), "RefreshModelsDevPricing() error")
	shared := modelsdev.NewClient(fetcher.cacheDir, nil)
	must.NoErr(t, shared.Load(), "refresh did not rewrite the shared cache")
	if _, _, ok := shared.Lookup("anthropic", "claude-opus-5"); !ok {
		t.Fatal("refreshed shared catalog missing first-party model")
	}

	// An incompatible snapshot is discarded rather than trusted.
	must.NoErr(t, os.WriteFile(cacheFile, []byte(`{"version":999,"entries":{"stale-model":{"input_cost_per_token":9e-06}}}`), 0o644))
	modelsDevStore = &modelsDevPricing{}
	if _, err := fetcher.GetPricingLocal("stale-model"); err == nil {
		t.Fatal("a projection from an older build must not be used")
	}
}

// A reseller that relists a model usually publishes input and output only.
// Letting it claim the bare name would silently drop the cache rates that
// dominate an agent's bill, so first-party providers claim it first.
func TestModelsDevPrefersFirstPartyRates(t *testing.T) {
	fetcher := newDirectoryFetcher(t, modelsDevFixture)
	must.NoErr(t, fetcher.RefreshModelsDevPricing(context.Background()), "RefreshModelsDevPricing() error")
	pricing, err := fetcher.GetPricingLocal("claude-opus-5")
	must.NoErr(t, err, "GetPricingLocal() error")
	if pricing.CacheReadInputTokenCost != 0.5/1_000_000 || pricing.CacheCreationInputTokenCost != 6.25/1_000_000 {
		t.Fatalf("bare name resolved to a reseller: %+v", pricing)
	}
	// The reseller is still addressable by its qualified name, and the cache
	// rates it does not publish fall back to the known card rather than reading
	// as free.
	qualified, err := fetcher.GetPricingLocal("some-reseller/claude-opus-5")
	must.NoErr(t, err, "qualified reseller lookup")
	if qualified.InputCostPerToken != 50.0/1_000_000 || qualified.CacheReadInputTokenCost == 0 {
		t.Fatalf("qualified reseller lookup = %+v", qualified)
	}
}

// A catalog entry that states input and output but omits cache rates would
// otherwise price cache reads at zero — most of an agent's bill.
func TestModelsDevKeepsBundledCacheRatesWhenTheCatalogOmitsThem(t *testing.T) {
	fetcher := newDirectoryFetcher(t, `{"anthropic": {"models": {
		"opus": {"cost": {"input": 5, "output": 25}}
	}}}`)
	must.NoErr(t, fetcher.RefreshModelsDevPricing(context.Background()), "RefreshModelsDevPricing() error")
	pricing, err := fetcher.GetPricingLocal("opus")
	must.NoErr(t, err, "GetPricingLocal() error")
	if pricing.InputCostPerToken != 5.0/1_000_000 {
		t.Fatalf("directory rate ignored: %+v", pricing)
	}
	bundled, _ := lookupBundledPricing("opus")
	if pricing.CacheReadInputTokenCost != bundled.CacheReadInputTokenCost ||
		pricing.CacheCreationInputTokenCost != bundled.CacheCreationInputTokenCost {
		t.Fatalf("cache rates zeroed by an incomplete catalog entry: %+v", pricing)
	}
}

func TestModelsDevUsageDiskReloadPreservesContextTier(t *testing.T) {
	fetcher := newDirectoryFetcher(t, modelsDevFixture)
	must.NoErr(t, fetcher.RefreshModelsDevPricing(context.Background()))
	before, err := fetcher.GetPricingLocal("gpt-5.6-sol-max")
	must.NoErr(t, err)
	// Simulate a new process: discard the derived in-memory projection, then
	// load only the shared disk catalog. ModelPricing's json:"-" fields must be
	// reconstructed from the source tier rather than lost in a projection cache.
	modelsDevStore = &modelsDevPricing{}
	reloaded := NewPricingFetcher()
	reloaded.cacheDir = fetcher.cacheDir
	reloaded.httpClient = &http.Client{Transport: rejectModelsDevNetwork{t: t}}
	after, err := reloaded.GetPricingLocal("gpt-5.6-sol-max")
	must.NoErr(t, err)
	if before != after || after.TieredThreshold != 272_000 || !after.WholeRequestTier ||
		after.InputCostPerTokenAbove200k != 8.0/1_000_000 ||
		after.OutputCostPerTokenAbove200k != 30.0/1_000_000 ||
		math.Abs(after.CacheReadCostAbove200k-0.8/1_000_000) > 1e-18 ||
		after.CacheCreationCostAbove200k != 10.0/1_000_000 {
		t.Fatalf("context tier changed on disk reload: before=%+v after=%+v", before, after)
	}
}

type rejectModelsDevNetwork struct{ t *testing.T }

func (r rejectModelsDevNetwork) RoundTrip(*http.Request) (*http.Response, error) {
	r.t.Error("local pricing lookup attempted network I/O")
	return nil, context.Canceled
}

func TestPublishedOneHourWritePriceBeatsTheMultiple(t *testing.T) {
	rate := func(v float64) *float64 { return &v }
	pricing, ok := modelsDevModelPricing(modelsdev.Cost{
		Input: rate(1), Output: rate(1), CacheWrite: rate(1.25), CacheWrite1h: rate(1.5),
		Tiers: []modelsdev.Tier{{Input: rate(2), Output: rate(2), CacheWrite: rate(2.5), CacheWrite1h: rate(3), Tier: modelsdev.TierBoundary{Type: "context", Size: 200_000}}},
	})
	if !ok {
		t.Fatal("no pricing")
	}
	entry := UsageEntry{CacheWriteTokens: 1_000_000, CacheWrite1hTokens: 1_000_000}
	if got := calculateCostWithPricing(entry, pricing); math.Abs(got-3) > 1e-9 {
		t.Fatalf("long-context one-hour writes cost %g, want 3", got)
	}
	if got := calculateCostWithPricing(withAggregate(entry), pricing); math.Abs(got-1.5) > 1e-9 {
		t.Fatalf("aggregated one-hour writes cost %g, want 1.5", got)
	}
	// LiteLLM publishes the same price under its own key.
	fetcher := NewPricingFetcher()
	must.NoErr(t, fetcher.parseData([]byte(`{"m":{"input_cost_per_token":1e-6,"cache_creation_input_token_cost_above_1hr":1.5e-6}}`)))
	if got := calculateCostWithPricing(withAggregate(entry), fetcher.cache["m"]); math.Abs(got-1.5) > 1e-9 {
		t.Fatalf("LiteLLM one-hour writes cost %g, want 1.5", got)
	}
}
