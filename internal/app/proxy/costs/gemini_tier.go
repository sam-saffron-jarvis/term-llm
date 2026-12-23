package costs

import (
	"fmt"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
	"github.com/term-llm/term-llm/internal/usage"
)

func isGeminiPaidTier(tier string) bool { return tier == "flex" || tier == "priority" }

// finishGeminiMoney settles which tier's rates apply to a generateContent
// response before pricing it.
func finishGeminiMoney(in pricing.MoneyInput, observed *usagetap.ObservedUsage, rates []pricing.MoneyRate, provider string, catalog catalogMoney, evidence moneyRequestEvidence) pricing.Money {
	var caveat string
	requested := evidence.geminiTier
	switch {
	case provider == "google" && in.Tier == "" && requested == "flex":
		in.Tier = requested
		caveat = "Google did not report the service tier; priced at the requested Flex rates."
	case provider == "google" && in.Tier == "" && requested == "priority":
		// Google may have downgraded it, and then bills Standard rates.
		caveat = "Google did not report the service tier of this Priority request; lower bound uses Standard rates."
	case (provider != "google" || in.Tier == "standard") && !hasExactMoneyRate(in, rates):
		// Price lists give Standard rates without a tier. A gateway has its own
		// prices, whichever of Google's tiers it uses.
		in.Tier = ""
	}
	money := finishTierMoney(in, observed, rates, provider, catalog, evidence)
	if caveat == "" || money.Amount == nil {
		return money
	}
	if requested == "priority" && *money.Amount > 0 {
		money.Kind = "estimated_floor"
	}
	money.Reason = strings.TrimSpace(money.Reason + " " + caveat)
	return money
}

func finishGeminiTierMoney(in pricing.MoneyInput, observed *usagetap.ObservedUsage, started time.Time, m pricing.Money) pricing.Money {
	if !singleReportedUsage(in, observed) || observed.Protocol != usagetap.Gemini || !catalogUsageMatches(in, observed) {
		m.Reason = "Gemini Flex and Priority prices require exact, complete single-response usage."
		return m
	}
	p, ok := usage.LookupOfflineGeminiTierPricing(in.Model, in.Tier, started)
	if !ok {
		m.Reason = fmt.Sprintf("No dated Gemini rate for the exact response model %q and service tier %q.", in.Model, in.Tier)
		return m
	}
	return pricing.OfflineTariff(in, p, observed.Usage.CacheWrite, m)
}
