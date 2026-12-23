package usage

import (
	"strings"
	"time"
)

const geminiLongContextThreshold = 200_000

// Google gives dates without a time zone. Its billing days are Pacific, where
// midnight is 08:00 UTC in winter.
var (
	geminiFlashListStart       = time.Date(2027, time.January, 1, 8, 0, 0, 0, time.UTC)
	geminiPaidCacheWritesStart = time.Date(2027, time.January, 12, 8, 0, 0, 0, time.UTC)
)

// Flex, then Priority rates of exact text model IDs, read 2026-12-23. A few
// charge more for audio input, which usage doesn't separate. Speech and image
// models are left out, as are models that only have Standard rates.
var (
	geminiTierRates = map[string][2]OfflineTokenPrices{
		"gemini-4-carbon":                    {{2_000_000, 10_000_000, 100_000, 0}, {7_200_000, 36_000_000, 360_000, 0}},
		"gemini-4-neon":                      {{1_500_000, 7_500_000, 75_000, 0}, {5_400_000, 27_000_000, 270_000, 0}},
		"gemini-4-hydrogen":                  {{750_000, 3_750_000, 37_500, 0}, {2_700_000, 13_500_000, 135_000, 0}},
		"gemini-helium":                      {{750_000, 3_750_000, 37_500, 0}, {2_700_000, 13_500_000, 135_000, 0}},
		"gemini-3.8-flash":                   {{750_000, 3_750_000, 75_000, 0}, {2_700_000, 13_500_000, 270_000, 0}},
		"gemini-3.6-flash":                   {{750_000, 3_750_000, 75_000, 0}, {2_700_000, 13_500_000, 270_000, 0}},
		"gemini-3.5-flash-lite":              {{150_000, 1_250_000, 20_000, 0}, {540_000, 4_500_000, 50_000, 0}},
		"gemini-3.1-flash-lite":              {{125_000, 750_000, 12_500, 0}, {450_000, 2_700_000, 45_000, 0}},
		"gemini-3.1-pro-preview":             {{1_000_000, 6_000_000, 200_000, 0}, {3_600_000, 21_600_000, 360_000, 0}},
		"gemini-3.1-pro-preview-customtools": {{1_000_000, 6_000_000, 200_000, 0}, {3_600_000, 21_600_000, 360_000, 0}},
		"gemini-3-flash-preview":             {{250_000, 1_500_000, 50_000, 0}, {900_000, 5_400_000, 90_000, 0}},
		"gemini-2.5-flash-lite":              {{50_000, 200_000, 10_000, 0}, {180_000, 720_000, 18_000, 0}},
	}
	geminiFlashPromo = [2]OfflineTokenPrices{{375_000, 1_875_000, 37_500, 0}, {1_350_000, 6_750_000, 135_000, 0}}
	geminiProLong    = [2]OfflineTokenPrices{{2_000_000, 9_000_000, 400_000, 0}, {7_200_000, 32_400_000, 720_000, 0}}
)

// LookupOfflineGeminiTierPricing returns Google's dated Flex or Priority rates,
// which models.dev doesn't list. The caller must establish the upstream, model
// and tier. An unknown start time gets the rates after every announced change.
func LookupOfflineGeminiTierPricing(model, tier string, started time.Time) (OfflinePricing, bool) {
	var column int
	var name string
	switch tier {
	case "flex":
		column, name = 0, "Flex"
	case "priority":
		column, name = 1, "Priority"
	default:
		return OfflinePricing{}, false
	}
	rates, ok := geminiTierRates[model]
	if !ok {
		return OfflinePricing{}, false
	}
	p := OfflinePricing{
		Currency: "USD",
		Source:   "Bundled Gemini pricing (https://ai.google.dev/gemini-api/docs/pricing) — " + name,
		AsOf:     "2026-12-23",
		Base:     rates[column],
	}
	before := func(change time.Time) bool { return !started.IsZero() && started.Before(change) }
	switch model {
	case "gemini-3.8-flash", "gemini-3.6-flash":
		if before(geminiFlashListStart) {
			p.Base = geminiFlashPromo[column]
			p.Source += " (promotion)"
		}
	case "gemini-3.1-pro-preview", "gemini-3.1-pro-preview-customtools":
		p.LongContext, p.LongContextThreshold = &geminiProLong[column], geminiLongContextThreshold
	}
	// Google announced paid writes for "all Gemini 4 models", without saying
	// whether that includes Helium. Assume so: responses don't count writes, so
	// this only marks the estimate as a lower bound.
	if (strings.HasPrefix(model, "gemini-4-") || model == "gemini-helium") && !before(geminiPaidCacheWritesStart) {
		p.Base.CacheWrite, p.CacheWriteTTL = p.Base.Input*5/4, "5m"
	}
	return p, true
}
