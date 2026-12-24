package opencompat

import (
	"encoding/json"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestReportedCostNeedsATrustedDollarAmount(t *testing.T) {
	receipt := core.UsageBilling{Mode: core.BillingReported, ReportedCostUSD: 0.5}
	free := core.UsageBilling{Mode: core.BillingReported}
	for _, tc := range []struct {
		body    string
		trusted bool
		want    core.UsageBilling
	}{
		{`{"cost":0.5}`, true, receipt},
		{`{"cost":0}`, true, free},
		{`{"cost":0.5}`, false, core.UsageBilling{}},
		{`{}`, true, core.UsageBilling{}},
		{`{"cost":null}`, true, core.UsageBilling{}},
		{`{"cost":-1}`, true, core.UsageBilling{}},
		{`{"cost":0.01,"is_byok":true}`, true, core.UsageBilling{}},
	} {
		var usage oaiUsage
		if err := json.Unmarshal([]byte(tc.body), &usage); err != nil {
			t.Fatal(err)
		}
		if got := usage.billing(tc.trusted); got != tc.want {
			t.Errorf("%s trusted=%t: %+v, want %+v", tc.body, tc.trusted, got, tc.want)
		}
	}
}
