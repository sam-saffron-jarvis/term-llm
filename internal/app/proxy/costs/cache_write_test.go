package costs

import (
	"fmt"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/app/proxy/requesthistory"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
	"github.com/term-llm/term-llm/internal/modelsdev"
)

// writesCatalog holds a snapshot as the models.dev client stores it, with
// one-hour prices already merged in.
func writesCatalog(t *testing.T) *modelsdev.Client {
	t.Helper()
	return proxyCatalog(t, `{"anthropic":{"models":{
	 "claude-opus-5-6":{"cost":{"input":4,"output":20,"cache_read":0.4,"cache_write":5,"cache_write_1h":8}},
	 "claude-haiku-5-5":{"cost":{"input":0.1,"output":0.5,"cache_read":0.01,"cache_write":0.125,"cache_write_1h":0.2,
	  "tiers":[{"input":0.5,"output":2.5,"cache_read":0.05,"cache_write":0.625,"cache_write_1h":1,"tier":{"type":"context","size":100000}}]}},
	 "no-1h":{"cost":{"input":4,"output":20,"cache_read":0.4,"cache_write":5}}
	}}}`)
}

// observedWrites runs real response bytes through the usage parser. A negative
// oneHour leaves out Anthropic's cache_creation breakdown.
func observedWrites(model string, writes, oneHour int64) usagetap.ObservedUsage {
	split := ""
	if oneHour >= 0 {
		split = fmt.Sprintf(`,"cache_creation":{"ephemeral_5m_input_tokens":%d,"ephemeral_1h_input_tokens":%d}`, writes-oneHour, oneHour)
	}
	parser := usagetap.New(usagetap.Messages, usagetap.JSON)
	parser.Feed(fmt.Appendf(nil, `{"type":"message","model":%q,"usage":{"input_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":%d%s,"output_tokens":0,"service_tier":"standard"}}`, model, writes, split))
	return usagetap.ObservedUsage{Protocol: usagetap.Messages, Usage: parser.Finish(true)}
}

func TestMoneyPricesOneHourCacheWritesApart(t *testing.T) {
	catalog := writesCatalog(t)
	tests := []struct {
		name            string
		model           string
		writes, oneHour int64
		want            int64
		kind, reason    string
	}{
		{"all one hour", "claude-opus-5-6", 1_000_000, 1_000_000, 8_000_000, "estimated", ""},
		{"all five minutes", "claude-opus-5-6", 1_000_000, 0, 5_000_000, "estimated", ""},
		{"mixed", "claude-opus-5-6", 1_000_000, 400_000, 6_200_000, "estimated", ""},
		{"long context", "claude-haiku-5-5", 200_000, 100_000, 162_500, "estimated", ""},
		{"unknown split", "claude-opus-5-6", 1_000_000, -1, 5_000_000, "estimated", "catalog default rate"},
		{"no published price", "no-1h", 1_000_000, 400_000, 5_000_000, "estimated_floor", "lower bound"},
		{"no published price needed", "no-1h", 1_000_000, 0, 5_000_000, "estimated", ""},
	}
	for _, billing := range []string{"pay_as_you_go", "plan"} {
		for _, tt := range tests {
			t.Run(billing+"/"+tt.name, func(t *testing.T) {
				route := providerplan.Route{Name: "claude", Upstream: "https://api.anthropic.com", Billing: billing}
				observed := observedWrites(tt.model, tt.writes, tt.oneHour)
				rec := requesthistory.Record{Outcome: "complete", Usage: &observed}
				finalizeWith(&rec, route, catalog)
				got := quotedMoney(*rec.Money)
				if got == nil || got.Amount == nil || *got.Amount != tt.want || got.Kind != tt.kind {
					t.Fatalf("money = %+v, want %s %d", got, tt.kind, tt.want)
				}
				if !strings.Contains(got.Reason, tt.reason) || tt.reason == "" && strings.Contains(strings.ToLower(got.Reason), "cache") {
					t.Fatalf("reason = %q, want %q", got.Reason, tt.reason)
				}
			})
		}
	}
}

func TestMoneyOfflineOpusPricesAttestedOneHourWrites(t *testing.T) {
	route := providerplan.Route{Name: "claude", Upstream: "https://api.anthropic.com", Billing: "pay_as_you_go"}
	observed := observedWrites("claude-opus-5", 1_000_000, 400_000)
	got := finishRequestMoney(offlineMoneyInput(route, observed), route, &observed, nil)
	// 600K at 6.25 USD/M plus 400K at 10 USD/M.
	if got.Kind != "estimated" || got.Amount == nil || *got.Amount != 7_750_000 || *got.Rate.CacheWrite != 6_250_000 || *got.Rate.CacheWrite1h != 10_000_000 {
		t.Fatalf("bundled one-hour price: %+v", got)
	}
}

func TestMoneyOwnerCardOneHourCacheWrites(t *testing.T) {
	route := providerplan.Route{Name: "claude", Upstream: "https://api.anthropic.com", Billing: "pay_as_you_go"}
	card := pricing.MoneyRate{Provider: "claude", Model: "claude-opus-5-6", Tier: "standard", Currency: "EUR", Source: "contract", AsOf: "2026-12-01",
		Input: moneyPtr(1), Output: moneyPtr(1), CacheWrite: moneyPtr(3_000_000)}
	price := func(card pricing.MoneyRate, oneHour int64) pricing.Money {
		observed := observedWrites("claude-opus-5-6", 1_000_000, oneHour)
		return finishRequestMoney(offlineMoneyInput(route, observed), route, &observed, []pricing.MoneyRate{card})
	}
	if got := price(card, 400_000); got.Amount == nil || *got.Amount != 3_000_000 || got.Kind != "estimated" || !strings.Contains(got.Reason, "no one-hour") {
		t.Fatalf("card without a one-hour price: %+v", got)
	}
	card.CacheWrite1h = moneyPtr(7_000_000)
	if got := price(card, 400_000); got.Amount == nil || *got.Amount != 4_600_000 || got.Reason != "" {
		t.Fatalf("card with a one-hour price: %+v", got)
	}
	if got := price(card, -1); got.Amount == nil || *got.Amount != 3_000_000 || !strings.Contains(got.Reason, "not reported") {
		t.Fatalf("card with an unknown split: %+v", got)
	}
	card.CacheWrite1h = moneyPtr(-1)
	if pricing.ValidateMoneyRates([]pricing.MoneyRate{card}) == nil {
		t.Fatal("negative one-hour price accepted")
	}
}
