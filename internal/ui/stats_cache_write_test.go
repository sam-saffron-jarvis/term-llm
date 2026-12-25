package ui

import (
	"math"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestSessionStatsPriceOneHourCacheWrites(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	usage := core.Usage{CacheWriteTokens: 1_000_000, CacheWrite1hTokens: 1_000_000}
	stats := NewSessionStats()
	stats.SetModel("claude-opus-5")
	stats.AddRequestUsage(usage)
	stats.AddCompactionUsageForModel("claude-opus-5", usage)
	cost, err := EstimateSessionStatsCost(stats, "")
	must.NoErr(t, err)
	if math.Abs(cost-20) > 1e-9 { // two writes at 2x the $5 input price
		t.Fatalf("cost = %g, want 20", cost)
	}
	if got := PriceAggregateUsage("claude-opus-5", usage).CostUSD; math.Abs(got-10) > 1e-9 {
		t.Fatalf("aggregate cost = %g, want 10", got)
	}
	if event := UsageEvent(usage); event.Write1hTokens != 1_000_000 {
		t.Fatalf("event = %+v", event)
	}
}

func TestSessionStatsPriceWebSearches(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	usage := core.Usage{InputTokens: 1_000_000, WebSearchRequests: 2}
	stats := NewSessionStats()
	stats.SetModel("claude-opus-5")
	stats.AddRequestUsage(usage)
	stats.AddSubagentUsageForModel("claude-opus-5", usage)
	cost, err := EstimateSessionStatsCost(stats, "")
	must.NoErr(t, err)
	if math.Abs(cost-10.04) > 1e-9 { // two requests: $5 of input and two 1-cent searches each
		t.Fatalf("cost = %g, want 10.04", cost)
	}
	if got := PriceAggregateUsage("claude-opus-5", usage).CostUSD; math.Abs(got-5.02) > 1e-9 {
		t.Fatalf("aggregate cost = %g, want 5.02", got)
	}
	if event := UsageEvent(usage); event.WebSearches != 2 {
		t.Fatalf("event = %+v", event)
	}
}
