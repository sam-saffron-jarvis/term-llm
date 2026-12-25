package anthropic

import (
	"encoding/json"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestStreamUsageTotals(t *testing.T) {
	tests := map[string]struct {
		start, delta string
		want         core.Usage
		baseline     int
	}{
		"native search bills every model call but keeps the prompt as context": {
			start:    `{"input_tokens":3336,"cache_creation_input_tokens":424,"cache_read_input_tokens":2115,"output_tokens":2}`,
			delta:    `{"input_tokens":3338,"cache_creation_input_tokens":14445,"cache_read_input_tokens":4654,"output_tokens":100,"server_tool_use":{"web_search_requests":1,"web_fetch_requests":0}}`,
			want:     core.Usage{InputTokens: 3338, CacheWriteTokens: 14445, CachedInputTokens: 4654, OutputTokens: 100, WebSearchRequests: 1, ContextTokens: 5975},
			baseline: 5975,
		},
		// Recorded from the live API; it reports how many searches ran, not a cost.
		"two native searches": {
			start:    `{"input_tokens":4,"cache_creation_input_tokens":3779,"cache_read_input_tokens":0,"output_tokens":2}`,
			delta:    `{"input_tokens":6,"cache_creation_input_tokens":22285,"cache_read_input_tokens":3779,"output_tokens":954,"server_tool_use":{"web_search_requests":2,"web_fetch_requests":0}}`,
			want:     core.Usage{InputTokens: 6, CacheWriteTokens: 22285, CachedInputTokens: 3779, OutputTokens: 954, WebSearchRequests: 2, ContextTokens: 4737},
			baseline: 4737,
		},
		"native fetch": {
			start:    `{"input_tokens":4,"cache_creation_input_tokens":4433}`,
			delta:    `{"input_tokens":6,"cache_creation_input_tokens":9000,"cache_read_input_tokens":4433,"output_tokens":10,"server_tool_use":{"web_fetch_requests":1}}`,
			want:     core.Usage{InputTokens: 6, CacheWriteTokens: 9000, CachedInputTokens: 4433, OutputTokens: 10, ContextTokens: 4447},
			baseline: 4447,
		},
		"no search repeats the start counters": {
			start:    `{"input_tokens":4,"cache_creation_input_tokens":214,"cache_read_input_tokens":4433}`,
			delta:    `{"input_tokens":4,"cache_creation_input_tokens":214,"cache_read_input_tokens":4433,"output_tokens":267,"server_tool_use":{"web_search_requests":0}}`,
			want:     core.Usage{InputTokens: 4, CacheWriteTokens: 214, CachedInputTokens: 4433, OutputTokens: 267},
			baseline: 4918,
		},
		"delta with only output keeps the start counters": {
			start:    `{"input_tokens":12,"cache_creation_input_tokens":3,"cache_read_input_tokens":40}`,
			delta:    `{"output_tokens":5}`,
			want:     core.Usage{InputTokens: 12, CacheWriteTokens: 3, CachedInputTokens: 40, OutputTokens: 5},
			baseline: 60,
		},
		"gateway reports the prompt only at the end": {
			start:    `{"input_tokens":0}`,
			delta:    `{"input_tokens":900,"cache_read_input_tokens":100,"output_tokens":5}`,
			want:     core.Usage{InputTokens: 900, CachedInputTokens: 100, OutputTokens: 5},
			baseline: 1005,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			state := &anthropicStreamState{}
			for _, raw := range []string{
				`{"type":"message_start","message":{"usage":` + tt.start + `}}`,
				// Totals are cumulative, so a repeated event changes nothing.
				`{"type":"message_delta","usage":` + tt.delta + `}`,
				`{"type":"message_delta","usage":` + tt.delta + `}`,
			} {
				var ev anthropicStreamEvent
				must.NoErr(t, json.Unmarshal([]byte(raw), &ev))
				must.NoErr(t, state.handle(ev))
			}
			if *state.lastUsage != tt.want {
				t.Errorf("usage = %+v, want %+v", *state.lastUsage, tt.want)
			}
			if got := state.lastUsage.ContextBaseline(); got != tt.baseline {
				t.Errorf("context baseline = %d, want %d", got, tt.baseline)
			}
		})
	}
}
