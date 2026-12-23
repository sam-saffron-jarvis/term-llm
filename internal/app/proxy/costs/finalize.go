package costs

import (
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/app/proxy/requesthistory"
	"github.com/term-llm/term-llm/internal/modelsdev"
)

// Finalize freezes the current price evidence at request finish. Tokens are
// provider assertions, not bills. A missing or malformed component never becomes
// an invented zero, and configured plan traffic is not proof of zero overage.
// It calls rates, which loads the operator's price cards, only when it needs them.
func Finalize(rec *requesthistory.Record, route providerplan.Route, catalog *modelsdev.Client, rates func() ([]pricing.MoneyRate, error)) {
	rec.Provider = route.Name
	rec.SpeedTierBasis = requestSpeedTierBasis(rec.Usage, route)
	input := pricing.MoneyInput{Billing: route.Billing, Provider: route.Name, UsageState: "unknown", RefusedBeforeDispatch: rec.Outcome == "denied" || rec.Outcome == "rate_limited", At: time.UnixMilli(rec.Started)}
	if money := reportedVeniceMoney(rec, input); money != nil {
		rec.Money = money
		return
	}
	if money := estimatedExaMoney(rec, route); money != nil {
		rec.Money = money
		return
	}
	if money := interactionsMoney(rec, input); money != nil {
		rec.Money = money
		return
	}
	if rec.Usage != nil {
		input = pricing.InputFromUsage(input, *rec.Usage)
		if rec.Outcome == "complete" && rec.Status >= 200 && rec.Status < 300 {
			if money := pricing.ReportedCopilot(input, rec.Usage.Usage.CopilotNanoAIU, rec.Ended); money != nil {
				rec.Money = money
				return
			}
		}
	}
	cards, err := rates()
	if err != nil {
		rec.Money = &pricing.Money{Billing: route.Billing, Kind: "unmeasured", Reason: "Price settings unavailable; no zero assumed."}
		return
	}
	money := finishRequestMoneyWithEvidence(input, route, rec.Usage, cards, newCatalogMoney(catalog, route), requestPricingEvidence(rec, route))
	rec.Money = &money
}

// reportedVeniceMoney only consumes the usage observer's trusted Venice field.
// It does not infer billing from the route's name or change its configuration.
// A reported amount (including zero) does not depend on any token rate card.
func reportedVeniceMoney(rec *requesthistory.Record, in pricing.MoneyInput) *pricing.Money {
	if rec.Outcome != "complete" || rec.Status < 200 || rec.Status >= 300 || rec.Ended <= 0 || rec.Usage == nil {
		return nil
	}
	amount := rec.Usage.Usage.VeniceCostMicros
	if amount == nil {
		return nil
	}
	switch in.Billing {
	case "", "unspecified":
		in.Billing = "pay_as_you_go"
	case "pay_as_you_go":
	default:
		return nil
	}
	in.Charge = &pricing.MoneyCharge{
		AmountMicros: *amount,
		Currency:     "USD",
		Source:       "Venice reported cost (1 DIEM = 1 USD)",
		AsOf:         time.UnixMilli(rec.Ended).UTC().Format(time.DateOnly),
	}
	money := pricing.CalculateMoney(in, nil)
	if money.Kind != "charged" {
		return nil
	}
	return &money
}
