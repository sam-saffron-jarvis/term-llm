package llm

import (
	"context"
	"os"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/proxyprofile"
)

// claudeRedirectEnv lists variables that point Claude Code away from its own
// login, at a gateway or a metered cloud account.
var claudeRedirectEnv = []string{"ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY"}

// providerBilling reports how a configured provider charges, using the native
// routing profiles' classification. A proxy route carries its own profile's. A
// custom endpoint has none, so who pays there is unknown rather than whatever
// the provider type usually implies.
func providerBilling(name string, pc config.ProviderConfig) core.BillingMode {
	if pc.ProxyBinding != "" {
		return profileBilling(pc.ProxyBills)
	}
	providerType := config.InferProviderType(name, pc.Type)
	if strings.TrimSpace(pc.URL) != "" || customProviderRoot(providerType, pc) {
		return core.BillingUnknown
	}
	if providerType == config.ProviderTypeClaudeBin && slices.ContainsFunc(claudeRedirectEnv, func(key string) bool {
		return pc.Env[key] != "" || os.Getenv(key) != ""
	}) {
		return core.BillingUnknown
	}
	profile, _ := proxyprofile.ForProvider(providerType)
	return profileBilling(profile.Billing)
}

func profileBilling(class string) core.BillingMode {
	switch class {
	case "pay_as_you_go":
		return core.BillingMetered
	case "plan":
		return core.BillingSubscription
	default: // Local and unspecified routes carry no evidence of a price.
		return core.BillingUnknown
	}
}

func customProviderRoot(providerType config.ProviderType, pc config.ProviderConfig) bool {
	switch providerType {
	case config.ProviderTypeOpenAI, config.ProviderTypeAnthropic, config.ProviderTypeOpenRouter:
		pc.Type, pc.Headers = providerType, nil // Extra headers do not change who bills.
		return UsesEndpointModelCatalog("", pc)
	default:
		return strings.TrimSpace(pc.BaseURL) != ""
	}
}

// stampBilling records which configured provider ran a request. A provider's
// own receipt survives only on the endpoint it is trusted for.
func (r *RetryProvider) stampBilling(u *core.Usage) {
	if u.Billing.Provider != "" {
		return // An inner wrapper already knows.
	}
	u.Billing.Provider = r.ConfiguredProviderKey()
	if r.billing != core.BillingMetered || u.Billing.Mode != core.BillingReported {
		u.Billing.Mode, u.Billing.ReportedCostUSD = r.billing, 0
	}
}

// stampPromptWarm covers cache repeats, which report usage without a stream.
func (r *RetryProvider) stampPromptWarm(ctx context.Context) context.Context {
	capture := core.PromptWarmCapture(ctx)
	if capture == nil {
		return ctx
	}
	return core.WithPromptWarmCapture(ctx, func(warm core.PromptWarm) {
		send := warm.Send
		warm.Send = func(ctx context.Context) (core.Usage, error) {
			usage, err := send(ctx)
			r.stampBilling(&usage)
			return usage, err
		}
		capture(warm)
	})
}
