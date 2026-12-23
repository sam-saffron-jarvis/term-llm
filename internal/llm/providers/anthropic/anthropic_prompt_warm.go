package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

// The default five-minute lifetime runs from the start of the last request that
// used the cache. A request may go out up to 15 seconds late.
const (
	anthropicWarmInterval    = 270 * time.Second
	anthropicMaxWarmInterval = 285 * time.Second
	// Six requests keep the cache for about 32 minutes.
	anthropicWarmRequests = 6
)

// offerPromptWarm lets the host repeat this request's prompt with max_tokens 0,
// which refreshes the cache without generating anything. The API rejects that
// together with budget thinking or a forced tool, and changing either would
// change the cached prompt.
func (p *AnthropicProvider) offerPromptWarm(ctx context.Context, params *anthropicMessagesRequest, call *anthropicCall, req core.Request) {
	capture := core.PromptWarmCapture(ctx)
	if capture == nil || !(p.client.usesPublicAPI() || p.client.delegatesAnthropic()) || (params.Thinking != nil && params.Thinking.Type == "enabled") ||
		(params.ToolChoice != nil && params.ToolChoice.Type != "auto" && params.ToolChoice.Type != "none") {
		return
	}
	started := time.Now()
	repeat := *call
	call.completed = func(usage *core.Usage) {
		if usage == nil || usage.PromptTokens() < core.MinPromptWarmTokens || usage.CachedInputTokens+usage.CacheWriteTokens == 0 {
			return
		}
		capture(core.PromptWarm{Model: params.Model, Started: started, Interval: anthropicWarmInterval, MaxInterval: anthropicMaxWarmInterval, DefaultOn: true, DefaultMaxRequests: anthropicWarmRequests, Expect: core.Usage{
			CachedInputTokens: usage.CachedInputTokens + usage.CacheWriteTokens, InputTokens: usage.InputTokens,
		}, Send: func(ctx context.Context) (core.Usage, error) {
			sent := time.Now()
			usage, err := p.client.warmPrompt(ctx, *params, repeat)
			if err == nil && usage.PromptCacheHit() {
				core.NotePromptCacheUse(ctx, req, sent)
			}
			return usage, err
		}})
	}
}

// delegatesAnthropic reports whether messages go through a credential-proxy
// route advertised as Anthropic's own API. Other delegated routes speak the
// same protocol. The binding is looked up for the operation, not the API root,
// because a more specific one can shadow the root.
func (c *anthropicClient) delegatesAnthropic() bool {
	if c.bedrock != nil || c.baseURL == nil {
		return false
	}
	b, ok := proxyclient.Lookup(c.baseURL.JoinPath("v1/messages").String())
	return ok && b.InferenceProfile == "anthropic" && proxyclient.SameRoot(c.baseURL.String(), b.Root) && b.SamePrincipal(proxyclient.Binding{Token: c.apiKey})
}

func (c *anthropicClient) warmPrompt(ctx context.Context, params anthropicMessagesRequest, call anthropicCall) (core.Usage, error) {
	params.MaxTokens, params.Stream = 0, false
	body, err := json.Marshal(params)
	if err != nil {
		return core.Usage{}, fmt.Errorf("marshal Anthropic request: %w", err)
	}
	// Go would forward the API key header to another host.
	httpClient, once := *c.httpClient, *c
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	once.httpClient = &httpClient
	resp, err := once.postMessages(ctx, body, call)
	if err != nil {
		return core.Usage{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return core.Usage{}, fmt.Errorf("Anthropic cache request: status %d", resp.StatusCode)
	}
	var message struct {
		Usage *anthropicUsage `json:"usage"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&message); err != nil {
		return core.Usage{}, fmt.Errorf("decode Anthropic cache response: %w", err)
	}
	if message.Usage == nil {
		return core.Usage{}, errors.New("Anthropic cache response has no usage")
	}
	usage := *message.Usage.promptUsage()
	usage.OutputTokens = int(message.Usage.OutputTokens)
	if usage.OutputTokens > 0 {
		return usage, errors.New("Anthropic cache request generated output")
	}
	return usage, nil
}

// promptUsage converts the prompt's counters.
func (u anthropicUsage) promptUsage() *core.Usage {
	return &core.Usage{
		InputTokens:        int(u.InputTokens),
		CachedInputTokens:  int(u.CacheReadInputTokens),
		CacheWriteTokens:   int(u.CacheCreationInputTokens),
		CacheWrite1hTokens: int(u.CacheCreation.Ephemeral1hInputTokens),
	}
}
