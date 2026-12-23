package cachewarm

import (
	"sync"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/usage"
)

// budget decides whether another request can still pay off. A batch may spend
// less than the cache miss it might avoid: what the next turn would pay extra
// to process the cached prefix again. The rest of the prompt costs the same
// either way.
type budget struct {
	prices *usage.ModelPricing // nil if unknown; then only the request limit applies
	next   core.Usage          // what the next request is expected to use
	spent  float64
}

var localPricing = sync.OnceValue(usage.NewPricingFetcher)

// localPrices finds a complete rate card for the first model that has one. It
// may read price files from disk but never uses the network.
func localPrices(output int, models ...string) *usage.ModelPricing {
	for _, model := range models {
		if model == "" {
			continue
		}
		p, ok := localPricing().GetExactPricingLocal(model)
		if ok && p.InputCostPerToken > 0 && p.CacheReadInputTokenCost > 0 && (output == 0 || p.OutputCostPerToken > 0) {
			return &p
		}
	}
	return nil
}

// cost prices one request. Without a write tariff, written tokens are input.
func (b *budget) cost(u core.Usage) float64 {
	entry := usage.UsageEntry{
		InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, CacheReadTokens: u.CachedInputTokens,
		CacheWriteTokens: u.CacheWriteTokens, CacheWrite1hTokens: u.CacheWrite1hTokens,
	}
	if b.prices.CacheCreationInputTokenCost <= 0 {
		entry.InputTokens += entry.CacheWriteTokens
		entry.CacheWriteTokens, entry.CacheWrite1hTokens = 0, 0
	}
	return b.prices.TokenCost(entry)
}

// miss is the extra cost of the next turn if the cache is gone.
func (b *budget) miss() float64 {
	if b.prices == nil {
		return 0
	}
	warm := core.Usage{InputTokens: b.next.InputTokens, CachedInputTokens: b.next.CachedInputTokens, CacheWriteTokens: b.next.CacheWriteTokens}
	cold := warm
	cold.CacheWriteTokens += cold.CachedInputTokens
	cold.CachedInputTokens = 0
	return b.cost(cold) - b.cost(warm)
}

// exhausted reports whether the next request would bring the total to a miss.
func (b *budget) exhausted() bool {
	const rounding = 1e-9 // equality counts
	return b.prices != nil && b.spent+b.cost(b.next) >= b.miss()*(1-rounding)
}

// observe accounts for a request. After a hit the next one is expected to use
// the same, even if this one wrote to the cache, and may generate output.
func (b *budget) observe(u core.Usage, hit bool, output int) {
	if b.prices != nil {
		b.spent += b.cost(u)
	}
	if hit {
		b.next = u
		b.next.OutputTokens = max(u.OutputTokens, output)
	}
}
