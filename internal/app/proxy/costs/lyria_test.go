package costs

import (
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/requesthistory"
	"github.com/term-llm/term-llm/internal/app/proxy/requestmeta"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
)

func TestLyriaMoneyRejectsUnsupportedRequestSettings(t *testing.T) {
	enabled := true
	for _, meta := range []requestmeta.Metadata{
		{State: "invalid"},
		{Stream: &enabled},
		{Background: &enabled},
		{ServiceTier: "priority"},
	} {
		r := requesthistory.Record{Outcome: "complete", Status: 200, RequestMeta: &meta, Usage: &usagetap.ObservedUsage{
			Protocol: usagetap.GeminiInteractions, Usage: usagetap.Usage{Model: "lyria-3.5", LyriaCompleted: true},
		}}
		if m := interactionsMoney(&r, pricing.MoneyInput{Billing: "pay_as_you_go"}); m == nil || m.Kind != "unmeasured" || m.Amount != nil {
			t.Fatalf("unsupported settings %+v produced a price: %+v", meta, m)
		}
	}
}

func TestLyriaMoneyEvidenceAndTokenRateIsolation(t *testing.T) {
	for _, tc := range []struct {
		name, billing, served, requested, outcome, want string
		status                                          int
		completed                                       bool
		micros                                          int64
	}{
		{"full song", "pay_as_you_go", "lyria-3.5", "lyria-3.5", "complete", "estimated", 200, true, 80000},
		{"clip", "pay_as_you_go", "lyria-3-clip-preview", "", "complete", "estimated", 200, true, 40000},
		{"model mismatch", "pay_as_you_go", "lyria-3.5", "lyria-3-clip-preview", "complete", "unmeasured", 200, true, 0},
		{"no published rate", "pay_as_you_go", "lyria-next", "", "complete", "unpriced", 200, true, 0},
		{"no completion", "pay_as_you_go", "lyria-3.5", "", "complete", "unmeasured", 200, false, 0},
		{"no HTTP success", "pay_as_you_go", "lyria-3.5", "", "complete", "unmeasured", 502, true, 0},
		{"interrupted", "pay_as_you_go", "lyria-3.5", "", "aborted", "unmeasured", 200, true, 0},
		{"plan", "plan", "lyria-3.5", "", "complete", "unmeasured", 200, true, 0},
		{"local", "local", "lyria-3.5", "", "complete", "none", 200, true, 0},
		{"unspecified", "", "lyria-3.5", "", "complete", "unspecified", 200, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := usagetap.ObservedUsage{Protocol: usagetap.GeminiInteractions, Usage: usagetap.Usage{
				Source: usagetap.Reported, Model: tc.served, Input: 10000, Output: 10000, LyriaCompleted: tc.completed,
			}}
			r := requesthistory.Record{Usage: &u, RequestMeta: &requestmeta.Metadata{Model: tc.requested}, Outcome: tc.outcome, Status: tc.status}
			base := pricing.MoneyInput{Billing: tc.billing, Provider: "gemini-paid"}
			if m := interactionsMoney(&r, base); m == nil || m.Kind != tc.want || (tc.micros == 0 && m.Amount != nil) || (tc.micros != 0 && (m.Amount == nil || *m.Amount != tc.micros)) {
				t.Fatalf("money = %+v, want kind %s and amount %d", m, tc.want, tc.micros)
			}
			rate := int64(1000000)
			in := pricing.InputFromUsage(pricing.MoneyInput{Billing: "pay_as_you_go", Provider: base.Provider}, u)
			price := pricing.CalculateMoney(in, []pricing.MoneyRate{{Provider: base.Provider, Model: tc.served, Input: &rate, Output: &rate, Source: "fixture", Currency: "USD", AsOf: "2026-12-01"}})
			if price.Amount != nil || price.Kind != "unmeasured" {
				t.Fatalf("an operator token card priced Interactions: %+v", price)
			}
		})
	}
}
