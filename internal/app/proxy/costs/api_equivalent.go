package costs

import (
	"net/url"
	"sort"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
)

func finishPlanAPIEquivalent(in pricing.MoneyInput, route providerplan.Route, observed *usagetap.ObservedUsage, rates []pricing.MoneyRate, catalog catalogMoney, evidence moneyRequestEvidence) *pricing.APIEquivalent {
	catalog = withGrokBuildFallback(route, in.Model, catalog)
	provider := offlinePriceProvider(route.Upstream)
	if !isChatGPTAPIEquivalentEndpoint(route) {
		return planAPIEquivalent(in, observed, rates, provider, catalog, evidence)
	}
	if ((in.UsageState == "reported" || in.UsageState == "partial") && evidence.requestTierUnavailable) || (!evidence.requestTierObserved && isOpenAISpeedTier(in.Tier)) {
		return pricing.APIEquivalentFromMoney(pricing.Money{Kind: "unpriced", Reason: "ChatGPT request service tier could not be established; the response tier is not used to infer a speed tier."}, in.Model)
	}
	switch evidence.requestedTier {
	case "":
		if evidence.requestTierObserved {
			in.Tier = "default"
		}
	case "standard", "auto":
		in.Tier = "default"
	default:
		in.Tier = evidence.requestedTier
	}
	equivalent := planAPIEquivalent(in, observed, rates, "openai", catalog, evidence)
	equivalent.Reason += " ChatGPT API equivalents use public OpenAI API rates for the exact response model; this does not assert the same product or charge."
	if evidence.requestedTier != "" {
		equivalent.Reason += " The service tier came from the request, not the response."
	}
	return equivalent
}

func planAPIEquivalent(in pricing.MoneyInput, observed *usagetap.ObservedUsage, rates []pricing.MoneyRate, provider string, catalog catalogMoney, evidence moneyRequestEvidence) *pricing.APIEquivalent {
	if equivalent := pricing.PlanAPIEquivalent(in, rates); equivalent.Kind != "unpriced" || in.Model == "" || (in.Tier == "" && catalog == nil) {
		return equivalent
	}
	m := finishTokenMoney(pricing.APIEquivalentInput(in), observed, rates, provider, catalog, evidence)
	return pricing.APIEquivalentFromMoney(m, in.Model)
}

// Account-backed ChatGPT has an explicit public API comparison, not an API
// tariff of its own. Accept only canonical backend roots used by the adapter;
// a route name, custom origin, model prefix or arbitrary path is not evidence.
func isChatGPTAPIEquivalentEndpoint(route providerplan.Route) bool {
	if route.Account == "" {
		return false
	}
	u, err := url.Parse(route.Upstream)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
		return false
	}
	if u.Host != "chatgpt.com" && u.Host != "chatgpt.com:443" {
		return false
	}
	switch u.Path {
	case "/backend-api/codex", "/backend-api/codex/":
		return true
	default:
		return false
	}
}

// Only plan rows contribute here. Legacy snapshots without an equivalent stay
// unpriced; reading history never fills them from today's rates. Invalid or
// overflowing estimates reduce coverage without changing actual spending.
func addAPIEquivalent(p *MoneyPeriod, equivalent *pricing.APIEquivalent) {
	if equivalent == nil || (equivalent.Kind != "estimated" && equivalent.Kind != "estimated_floor") {
		p.APIEquivalentUnpriced++
		return
	}
	m := pricing.Money{Kind: equivalent.Kind, Amount: equivalent.Amount, Currency: equivalent.Currency, Source: equivalent.Source, AsOf: equivalent.AsOf}
	if (m.Kind == "estimated_floor" && (m.Amount == nil || *m.Amount <= 0)) || !addMoneyTotal(&p.APIEquivalentTotals, m) {
		p.APIEquivalentUnpriced++
		return
	}
	p.APIEquivalentCovered++
}

func finalizeAPIEquivalentTotals(p *MoneyPeriod) {
	sort.Slice(p.APIEquivalentTotals, func(i, j int) bool { return p.APIEquivalentTotals[i].Currency < p.APIEquivalentTotals[j].Currency })
	for i := range p.APIEquivalentTotals {
		t := &p.APIEquivalentTotals[i]
		t.Qualifier = "about"
		if t.Floor > 0 || p.APIEquivalentUnpriced > 0 {
			t.Qualifier = "at_least"
		}
	}
}
