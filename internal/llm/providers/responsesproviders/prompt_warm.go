package responsesproviders

import (
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/llm/providers/responses"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

const (
	// warmInterval suits caches that can expire after five idle minutes.
	warmInterval = 270 * time.Second
	// longWarmInterval suits GPT-5.6 and later, whose caches last at least 30
	// minutes on the OpenAI API. ChatGPT documents no lifetime, so there it is
	// best effort: gpt-6-luna still hit after 26m40s idle in live tests.
	longWarmInterval = 27 * time.Minute
)

// promptWarmPolicy covers OpenAI's own API, directly or through a delegated
// proxy route. Other gateways may ignore the output limit.
func (p *OpenAIProvider) promptWarmPolicy(model string) responses.PromptWarmPolicy {
	official := isOpenAIAPI(p.endpoint.BaseURL)
	switch {
	case !official && !p.delegatesOpenAI():
		return responses.PromptWarmPolicy{}
	case hasLongPromptCache(model):
		// A route's upstream might not know prewarm and generate a full reply.
		return responses.PromptWarmPolicy{Interval: longWarmInterval, Prewarm: official}
	default:
		return responses.PromptWarmPolicy{Interval: warmInterval}
	}
}

func (p *ChatGPTProvider) promptWarmPolicy(model string) responses.PromptWarmPolicy {
	if p.baseURL != "" && !p.delegatesChatGPT() {
		return responses.PromptWarmPolicy{}
	}
	if hasLongPromptCache(model) {
		return responses.PromptWarmPolicy{Interval: longWarmInterval}
	}
	return responses.PromptWarmPolicy{Interval: warmInterval}
}

// delegatesChatGPT checks the actual operation, like delegatesOpenAI.
func (p *ChatGPTProvider) delegatesChatGPT() bool {
	b, ok := proxyclient.Lookup(p.baseURL + "/responses")
	return ok && p.creds != nil && b.InferenceProfile == "chatgpt" && proxyclient.SameRoot(p.baseURL, b.Root) &&
		b.SamePrincipal(proxyclient.Binding{Kind: "chatgpt", Token: p.creds.AccessToken})
}

func isOpenAIAPI(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	host := strings.ToLower(u.Host)
	return host == "api.openai.com" || strings.HasSuffix(host, ".api.openai.com") // data residency regions
}

// hasLongPromptCache reports whether model is GPT-5.6 or later.
func hasLongPromptCache(model string) bool {
	version, ok := strings.CutPrefix(strings.ToLower(model), "gpt-")
	if !ok {
		return false
	}
	version, _, _ = strings.Cut(version, "-")
	majorText, minorText, _ := strings.Cut(version, ".")
	major, err := strconv.Atoi(majorText)
	if err != nil {
		return false
	}
	minor, _ := strconv.Atoi(minorText)
	return major > 5 || (major == 5 && minor >= 6)
}
