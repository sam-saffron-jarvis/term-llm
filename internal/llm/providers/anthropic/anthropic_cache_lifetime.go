package anthropic

import (
	"context"

	"github.com/term-llm/term-llm/internal/llm/core"
)

const anthropicCacheOneHour = "1h"

// applyCacheLifetime moves every cache breakpoint to the one-hour lifetime when
// the host asks for it, and reports whether it did. Mixing lifetimes would need
// the longer ones first.
func (p *AnthropicProvider) applyCacheLifetime(ctx context.Context, params *anthropicMessagesRequest, req core.Request) bool {
	if !p.usesAnthropicAPI() || !core.UseExtendedPromptCache(ctx, req) {
		return false
	}
	extend := func(cc *anthropicCacheControl) {
		if cc != nil {
			cc.TTL = anthropicCacheOneHour
		}
	}
	for i := range params.Tools {
		extend(params.Tools[i].CacheControl)
	}
	for _, block := range params.System {
		extend(block.CacheControl)
	}
	for _, message := range params.Messages {
		for _, block := range message.Content {
			switch b := block.(type) {
			case *anthropicTextBlock:
				extend(b.CacheControl)
			case *anthropicImageBlock:
				extend(b.CacheControl)
			case *anthropicToolResultBlock:
				extend(b.CacheControl)
			}
		}
	}
	return true
}
