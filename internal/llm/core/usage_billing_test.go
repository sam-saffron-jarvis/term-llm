package core

import "testing"

func TestUsageAddMergesBilling(t *testing.T) {
	usage := func(b UsageBilling) Usage { return Usage{InputTokens: 1, Billing: b} }
	receipt := UsageBilling{Provider: "p", Mode: BillingReported, ReportedCostUSD: 1}
	metered := UsageBilling{Provider: "p", Mode: BillingMetered, PriceModel: "k"}
	plan := UsageBilling{Provider: "q", Mode: BillingSubscription}
	for name, tc := range map[string]struct {
		in   []Usage
		want UsageBilling
	}{
		"first work sets it":           {[]Usage{usage(metered)}, metered},
		"empty usage changes nothing":  {[]Usage{usage(metered), {}}, metered},
		"receipts add up":              {[]Usage{usage(receipt), usage(receipt)}, UsageBilling{Provider: "p", Mode: BillingReported, ReportedCostUSD: 2}},
		"a missing receipt is metered": {[]Usage{usage(receipt), usage(UsageBilling{Provider: "p", Mode: BillingMetered})}, UsageBilling{Provider: "p", Mode: BillingMetered}},
		"plan and metered disagree":    {[]Usage{usage(metered), usage(plan)}, UsageBilling{}},
		"unknown is not absorbed":      {[]Usage{usage(plan), usage(UsageBilling{})}, UsageBilling{}},
	} {
		var total Usage
		for _, u := range tc.in {
			total.Add(u)
		}
		if total.Billing != tc.want {
			t.Errorf("%s: %+v, want %+v", name, total.Billing, tc.want)
		}
	}
}
