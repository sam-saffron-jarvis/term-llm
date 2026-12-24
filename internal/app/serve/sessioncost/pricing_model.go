package sessioncost

import (
	"strings"

	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/bedrock"
	"github.com/term-llm/term-llm/internal/session"
)

// RowBilling never replaces evidence recorded at request time. Older rows
// carry only a local alias. A matching Bedrock turn can recover the profile
// from the saved provider name, not today's (possibly changed) model_map.
// Never apply the session's provider to a delegate or independent helper.
func RowBilling(display, sessionModel string, row session.ModelUsage) core.UsageBilling {
	if row.Billing != (core.UsageBilling{}) || row.Model == "" || row.Model != sessionModel ||
		!strings.HasPrefix(display, "Bedrock (") || !strings.HasSuffix(display, ")") {
		return row.Billing
	}
	switch row.Kind {
	case session.ModelUsageMain, session.ModelUsageCompaction, session.ModelUsageCacheKeepalive:
	default:
		return row.Billing
	}
	// The signing region is not the profile: a US endpoint can run global.
	bill := core.UsageBilling{Mode: core.BillingMetered}
	id := appruntime.ExtractModelFromProviderName(display)
	if _, ok := bedrock.OpenAIModelName(id); ok && !strings.ContainsAny(id, " /()") {
		bill.PriceModel = "amazon-bedrock/" + id
	}
	return bill
}
