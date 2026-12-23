package costs

import (
	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
)

import "testing"

func TestMoneyOpenAISpeedKeepsEvidenceAndOwnerPrecedence(t *testing.T) {
	route := providerplan.Route{Name: "official", Upstream: "https://api.openai.com/v1", Billing: "pay_as_you_go"}
	o := offlineObserved("gpt-6.2-sol", "fast", 10_000, 2_000, 1_000)
	for _, tc := range []struct {
		name   string
		change func(*usagetap.ObservedUsage, *providerplan.Route)
	}{
		{"multi-response", func(o *usagetap.ObservedUsage, _ *providerplan.Route) { o.Usage.Turns = 2 }},
		{"missing cache reads", func(o *usagetap.ObservedUsage, _ *providerplan.Route) { o.Usage.CachedInput = -1 }},
		{"ambiguous", func(o *usagetap.ObservedUsage, _ *providerplan.Route) { o.Usage.Ambiguous = true }},
		{"non-first-party", func(_ *usagetap.ObservedUsage, r *providerplan.Route) {
			r.Upstream = "https://api.openai.com.example/v1"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, route := o, route
			tc.change(&o, &route)
			if m := finishRequestMoney(offlineMoneyInput(route, o), route, &o, nil); m.Amount != nil {
				t.Fatal("unsupported evidence priced", m)
			}
		})
	}
	// A reported write uses the owner's exact card if configured, including
	// an override keyed by the legacy Fast alias.
	o.Usage.CacheWrite = 4_000
	card := pricing.MoneyRate{Provider: route.Name, Model: o.Usage.Model, Tier: "fast", Currency: "USD", Source: "operator", AsOf: "2026-12-01", Input: moneyPtr(1_000_000), Output: moneyPtr(1_000_000), CacheRead: moneyPtr(500_000), CacheWrite: moneyPtr(2_000_000)}
	in := offlineMoneyInput(route, o)
	if m := finishRequestMoney(in, route, &o, []pricing.MoneyRate{card}); m.Amount == nil || *m.Amount != 14_000 || m.Source != "operator" {
		t.Fatal("owner card lost", m)
	}
	card.CacheWrite = nil
	if m := finishRequestMoney(in, route, &o, []pricing.MoneyRate{card}); m.Amount != nil || m.Kind != "unpriced" {
		t.Fatal("bundled rate filled an incomplete owner card", m)
	}
}
