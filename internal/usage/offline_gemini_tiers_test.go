package usage

import (
	"strings"
	"testing"
	"time"
)

func TestOfflineGeminiTierPricing(t *testing.T) {
	flashList := time.Date(2027, time.January, 1, 8, 0, 0, 0, time.UTC)
	paidWrites := time.Date(2027, time.January, 12, 8, 0, 0, 0, time.UTC)
	earlier := time.Date(2026, time.December, 23, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, model, tier, label string
		at                       time.Time
		base                     OfflineTokenPrices
	}{
		{"flex", "gemini-4-hydrogen", "flex", "Flex", earlier, OfflineTokenPrices{750_000, 3_750_000, 37_500, 0}},
		{"priority", "gemini-4-hydrogen", "priority", "Priority", earlier, OfflineTokenPrices{2_700_000, 13_500_000, 135_000, 0}},
		{"free writes end", "gemini-4-carbon", "flex", "Flex", paidWrites.Add(-time.Millisecond), OfflineTokenPrices{2_000_000, 10_000_000, 100_000, 0}},
		{"paid writes", "gemini-4-carbon", "flex", "Flex", paidWrites, OfflineTokenPrices{2_000_000, 10_000_000, 100_000, 2_500_000}},
		{"paid Priority writes", "gemini-4-neon", "priority", "Priority", paidWrites, OfflineTokenPrices{5_400_000, 27_000_000, 270_000, 6_750_000}},
		{"Helium may have paid writes", "gemini-helium", "flex", "Flex", paidWrites, OfflineTokenPrices{750_000, 3_750_000, 37_500, 937_500}},
		{"unknown time may have paid writes", "gemini-4-hydrogen", "flex", "Flex", time.Time{}, OfflineTokenPrices{750_000, 3_750_000, 37_500, 937_500}},
		{"Gemini 3 writes stay free", "gemini-3.8-flash", "flex", "Flex", paidWrites, OfflineTokenPrices{750_000, 3_750_000, 75_000, 0}},
		{"promotion", "gemini-3.8-flash", "flex", "Flex (promotion)", flashList.Add(-time.Millisecond), OfflineTokenPrices{375_000, 1_875_000, 37_500, 0}},
		{"Priority promotion", "gemini-3.6-flash", "priority", "Priority (promotion)", flashList.Add(-time.Millisecond), OfflineTokenPrices{1_350_000, 6_750_000, 135_000, 0}},
		{"promotion over", "gemini-3.6-flash", "priority", "Priority", flashList, OfflineTokenPrices{2_700_000, 13_500_000, 270_000, 0}},
		{"no promotion at unknown time", "gemini-3.8-flash", "flex", "Flex", time.Time{}, OfflineTokenPrices{750_000, 3_750_000, 75_000, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, ok := LookupOfflineGeminiTierPricing(tc.model, tc.tier, tc.at)
			if !ok || p.Currency != "USD" || p.AsOf != "2026-12-23" || !strings.HasSuffix(p.Source, " — "+tc.label) || p.Base != tc.base || p.LongContext != nil {
				t.Fatalf("%+v", p)
			}
		})
	}
	for _, model := range []string{"gemini-3.1-pro-preview", "gemini-3.1-pro-preview-customtools"} {
		flex, _ := LookupOfflineGeminiTierPricing(model, "flex", earlier)
		priority, _ := LookupOfflineGeminiTierPricing(model, "priority", earlier)
		if flex.LongContextThreshold != 200_000 || *flex.LongContext != (OfflineTokenPrices{2_000_000, 9_000_000, 400_000, 0}) ||
			priority.LongContextThreshold != 200_000 || *priority.LongContext != (OfflineTokenPrices{7_200_000, 32_400_000, 720_000, 0}) {
			t.Fatalf("%s long context: %+v, %+v", model, flex, priority)
		}
	}
	for _, tc := range [][2]string{{"gemini-4-hydrogen", "standard"}, {"gemini-4-hydrogen", ""}, {"gemini-3.5-flash", "flex"}, {"gemini-4-hydrogen-001", "flex"}} {
		if p, ok := LookupOfflineGeminiTierPricing(tc[0], tc[1], earlier); ok {
			t.Errorf("%v has no published rate, got %+v", tc, p)
		}
	}
}
