package costs

import (
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
)

func TestTypeSafePriceCardOverridesBundledRate(t *testing.T) {
	const model = "jev-1.13.0"
	route := providerplan.Route{Name: "my-typesafe", Upstream: "https://api.typesafe.ai", Billing: "pay_as_you_go"}
	tap := usagetap.New(usagetap.TypeSafeSystemOne, usagetap.JSON)
	tap.Feed([]byte(`{"model":"jev-1.13.0","usage":{"input_tokens":10000,"output_tokens":300}}`))
	observed := usagetap.ObservedUsage{Protocol: usagetap.TypeSafeSystemOne, Usage: tap.Finish(true)}
	in := pricing.InputFromUsage(pricing.MoneyInput{Billing: route.Billing, Provider: route.Name}, observed)
	card := pricing.MoneyRate{Provider: route.Name, Model: model, Currency: "USD", Source: "operator", AsOf: "2026-11-22", Input: moneyPtr(84000), Output: moneyPtr(0)}
	for _, tc := range []struct {
		cards []pricing.MoneyRate
		want  int64
	}{
		{nil, 420},
		{[]pricing.MoneyRate{card}, 840},
	} {
		m := finishRequestMoney(in, route, &observed, tc.cards)
		if m.Kind != "estimated" || m.Amount == nil || *m.Amount != tc.want || m.Rate == nil || m.Rate.Model != model {
			t.Fatalf("expected %d USD micros with model rate snapshot, got %+v", tc.want, m)
		}
	}
}

func TestJev116IntroductoryPriceEndsWithTheYear(t *testing.T) {
	route := providerplan.Route{Name: "typesafe", Upstream: "https://api.typesafe.ai", Billing: "pay_as_you_go"}
	tap := usagetap.New(usagetap.TypeSafeSystemOne, usagetap.JSON)
	tap.Feed([]byte(`{"model":"jev-1.16.0","usage":{"input_tokens":10000,"output_tokens":300}}`))
	observed := usagetap.ObservedUsage{Protocol: usagetap.TypeSafeSystemOne, Usage: tap.Finish(true)}
	newYear := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		at   time.Time
		want int64
	}{
		{newYear.Add(-time.Millisecond), 210},
		{newYear, 420},
		{time.Time{}, 420},
	} {
		in := pricing.InputFromUsage(pricing.MoneyInput{Billing: route.Billing, Provider: route.Name, At: tc.at}, observed)
		if m := finishRequestMoney(in, route, &observed, nil); m.Amount == nil || *m.Amount != tc.want {
			t.Errorf("at %s: got %+v, want %d micros", tc.at, m, tc.want)
		}
	}
}
