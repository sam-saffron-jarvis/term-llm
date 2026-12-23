package usage

import (
	"math"
	"testing"
)

// A new install has no price files, so current models must be bundled. Rates
// are per million tokens: input, read, write, output.
func TestCurrentModelsAreBundled(t *testing.T) {
	for model, want := range map[string][4]float64{
		"claude-opus-5-6":   {4, .2, 5, 20},
		"claude-opus-5-5":   {4, .2, 5, 20},
		"claude-sonnet-5-6": {2, .1, 2.5, 10},
		"claude-sonnet-5-5": {2, .1, 2.5, 10},
		"claude-fable-5-2":  {8, .2, 10, 40},
		"claude-haiku-5-5":  {.1, .01, .125, .5},
		"gpt-6-luna":        {.1, .01, .125, .5},
	} {
		p, err := NewPricingFetcher().GetPricingLocal(model)
		got := [4]float64{p.InputCostPerToken * 1e6, p.CacheReadInputTokenCost * 1e6, p.CacheCreationInputTokenCost * 1e6, p.OutputCostPerToken * 1e6}
		for i := range want {
			if err != nil || math.Abs(got[i]-want[i]) > 1e-9 {
				t.Errorf("%s = %v, %v; want %v", model, got, err, want)
				break
			}
		}
	}
	haiku, _ := NewPricingFetcher().GetPricingLocal("claude-haiku-5-5")
	for read, want := range map[int]float64{99_999: .099999*.01 + .000001*.1, 100_000: 5 * (.1*.01 + .000001*.1)} {
		if got := haiku.TokenCost(UsageEntry{CacheReadTokens: read, InputTokens: 1}); math.Abs(got-want) > 1e-12 {
			t.Errorf("Haiku with %d cached tokens = %v, want %v", read, got, want)
		}
	}
}
