package sessioncost

import (
	"cmp"
	"testing"

	"github.com/term-llm/term-llm/internal/session"
)

func TestPricingModelRespectsRecordedProfile(t *testing.T) {
	for _, tc := range []struct{ display, model, want string }{
		{"Bedrock (global.openai.gpt-6.2-sol, us-west-2)", "sol", "amazon-bedrock/global.openai.gpt-6.2-sol"},
		{"Bedrock (us.openai.gpt-6.2-sol, effort=high, us-west-2)", "sol", "amazon-bedrock/us.openai.gpt-6.2-sol"},
		{"Bedrock (us.openai.gpt-6.2-sol, us-west-2)", "other", "other"},
		{"Other (us.openai.gpt-6.2-sol, us-west-2)", "sol", "sol"},
		{"Bedrock (arn:aws:bedrock:profile, us-west-2)", "sol", "sol"},
		{"bedrock", "sol", "sol"},
	} {
		row := session.ModelUsage{Model: tc.model, Kind: session.ModelUsageMain}
		bill := RowBilling(tc.display, "sol", row)
		if got := cmp.Or(bill.PriceModel, row.Model); got != tc.want {
			t.Errorf("%q, %q: got %q, want %q", tc.display, tc.model, got, tc.want)
		}
	}
}
