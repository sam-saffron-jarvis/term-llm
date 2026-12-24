package costs

import (
	"math"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
	"github.com/term-llm/term-llm/internal/modelsdev"
	"github.com/term-llm/term-llm/internal/proxyprofile"
	"github.com/term-llm/term-llm/internal/usage"
)

// catalogMoney prices an exact catalog entry without doing network or disk I/O.
// The boolean distinguishes an absent entry from an entry with incomplete rates:
// published-but-incomplete rates must not be filled from an older bundled table.
type catalogMoney func(pricing.MoneyInput, *usagetap.ObservedUsage) (pricing.Money, bool)

func newCatalogMoney(catalog *modelsdev.Client, route providerplan.Route) catalogMoney {
	if catalog == nil {
		return nil
	}
	return func(in pricing.MoneyInput, observed *usagetap.ObservedUsage) (pricing.Money, bool) {
		provider := catalogProvider(route, catalog)
		bedrock := provider == "amazon-bedrock"
		if provider == "" || in.Model == "" || (bedrock && (observed == nil || (observed.Protocol != usagetap.Bedrock && observed.Protocol != usagetap.Responses))) {
			return pricing.Money{}, false
		}
		model, fetched, found, comparison := lookupCatalogModel(catalog, route, provider, in.Model)
		if !found {
			return pricing.Money{}, false
		}
		var writeTTL string
		if provider == "openai" && observed != nil && observed.Protocol == usagetap.Responses && observed.Usage.CacheWrite != 0 {
			p, _ := usage.LookupOfflinePricing(provider, in.Model)
			writeTTL = p.CacheWriteTTL
		}
		// Bedrock's OpenAI models have one cache lifetime, so the catalog's write
		// rate is exact there and needs no TTL.
		if !catalogUsageMatchesWithWrites(in, observed, bedrock || writeTTL != "") || (comparison != "" && !isSingleGrokBuildResponse(observed)) {
			return pricing.Money{Billing: in.Billing, Kind: "unpriced", Reason: "Usage cannot be matched to catalog token rates."}, true
		}
		// xAI documents the public 4.7 long-context tier as starting at 200K,
		// inclusive. Keep this exception scoped to the 4.7 Build comparison.
		inclusiveThreshold := 0
		if comparison != "" && in.Model == "grok-4.7-build" {
			inclusiveThreshold = 200_000
		}
		money := pricing.CatalogMoney(in, provider, model, fetched, observed.Usage.Turns, inclusiveThreshold)
		// Keep the catalog's own frozen rate card. A missing write count or
		// TTL can establish only a lower bound, never an exact zero premium.
		if card := money.Rate; writeTTL != "" && card != nil && card.CacheWrite != nil && *card.CacheWrite >= *card.Input {
			return pricing.OpenAICard(in, *card, observed.Usage.CacheWrite, writeTTL), true
		}
		if money.Amount != nil && comparison != "" {
			money.Reason = comparison
		}
		return money, true
	}
}

// Prefer the exact catalog entry, even if it has incomplete prices. On the
// native Grok plan only, standard Build IDs can use their matching public model.
func lookupCatalogModel(catalog *modelsdev.Client, route providerplan.Route, provider, id string) (modelsdev.Model, time.Time, bool, string) {
	model, fetched, found := catalog.Lookup(provider, id)
	if !found && provider == "xai" {
		if base := grokBuildAPIModel(id); base != "" && isGrokBuildPlan(route) {
			model, fetched, found = catalog.Lookup(provider, base)
			return model, fetched, found, "Compared with public " + base + " API token rates."
		}
	}
	return model, fetched, found, ""
}

func catalogUsageMatches(in pricing.MoneyInput, observed *usagetap.ObservedUsage) bool {
	return catalogUsageMatchesWithWrites(in, observed, false)
}

func catalogUsageMatchesWithWrites(in pricing.MoneyInput, observed *usagetap.ObservedUsage, allowOpenAIWrites bool) bool {
	if observed == nil || observed.Usage.Ambiguous || in.UsageState != "reported" || observed.Usage.Source != usagetap.Reported {
		return false
	}
	if observed.Protocol == usagetap.TypeSafeSystemOne {
		return offlineUsageMatches("typesafe", in, *observed)
	}
	u := observed.Usage
	if u.Model != in.Model || u.Input < 0 || u.Output < 0 || u.CachedInput < 0 || in.InputTokens < 0 || in.OutputTokens < 0 || in.CacheReadTokens < 0 || in.CacheWriteTokens < 0 {
		return false
	}
	switch observed.Protocol {
	case usagetap.Messages, usagetap.Bedrock:
		return u.CacheWrite >= 0 && in.InputTokens == u.Input && in.OutputTokens == u.Output && in.CacheReadTokens == u.CachedInput && in.CacheWriteTokens == u.CacheWrite
	case usagetap.Responses:
		return (u.CacheWrite <= 0 || allowOpenAIWrites) && openAITokenSplitMatches(in, *observed)
	case usagetap.ChatCompletions, usagetap.Gemini:
		output := u.Output
		if observed.Protocol == usagetap.Gemini {
			if u.Reasoning < 0 || u.Reasoning > math.MaxInt64-output {
				return false
			}
			output += u.Reasoning
		}
		return u.CachedInput <= u.Input && u.CacheWrite <= 0 && in.InputTokens == u.Input-u.CachedInput && in.OutputTokens == output && in.CacheReadTokens == u.CachedInput && in.CacheWriteTokens == 0
	default:
		return false
	}
}

// Bedrock has no fixed profile or catalog API root: each AWS signing account
// uses its own regional runtime. The region is not a model or tariff prefix.
var bedrockRuntimeRoot = regexp.MustCompile(`^https://bedrock-runtime\.[a-z]{2}(-[a-z]+)+-[0-9]+\.amazonaws\.com$`)

// Reuse the canonical native-client routing table rather than maintaining a
// second endpoint registry. Catalog API metadata also supports other providers.
// Route names, arbitrary model prefixes and lookalike hosts establish nothing.
func catalogProvider(route providerplan.Route, catalog *modelsdev.Client) string {
	if provider := offlinePriceProvider(route.Upstream); provider != "" {
		return provider
	}
	if usagetap.IsMistralRoot(route.Upstream) {
		return "mistral"
	}
	if isChatGPTAPIEquivalentEndpoint(route) {
		return "openai"
	}
	endpoint := priceEndpoint(route.Upstream)
	if endpoint == "" {
		return ""
	}
	if route.Account != "" && bedrockRuntimeRoot.MatchString(endpoint) {
		return "amazon-bedrock"
	}
	for _, profile := range catalogProfiles()[endpoint] {
		if !profile.requiresAccount || route.Account != "" {
			return profile.provider
		}
	}
	provider, _ := catalog.ProviderForAPI(route.Upstream)
	return provider
}

type catalogProfile struct {
	provider        string
	requiresAccount bool
}

// Normalize the built-in endpoints once, preserving profile order for shared
// endpoints. Never cache routes, account decisions or the refreshable catalog.
var catalogProfiles = sync.OnceValue(func() map[string][]catalogProfile {
	profiles := make(map[string][]catalogProfile)
	for _, profile := range proxyprofile.All() {
		endpoint := priceEndpoint(profile.Upstream)
		if endpoint == "" {
			continue
		}
		provider := string(profile.Provider)
		if profile.ID == "opencode-go-messages" || profile.ID == "opencode-go-gemini" {
			provider = "opencode-go"
		}
		switch provider {
		case "gemini", "agy-bin":
			provider = "google"
		case "zen":
			provider = "opencode"
		case "claude-bin":
			provider = "anthropic"
		case "grok", "grok-bin":
			provider = "xai"
		case "copilot":
			provider = "github-copilot"
		case "chatgpt":
			provider = "openai"
		}
		if provider != "" {
			profiles[endpoint] = append(profiles[endpoint], catalogProfile{provider, profile.Account != ""})
		}
	}
	return profiles
})

func priceEndpoint(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
		return ""
	}
	host := strings.ToLower(u.Host)
	host = strings.TrimSuffix(host, ":443")
	return "https://" + host + strings.TrimSuffix(u.Path, "/")
}
