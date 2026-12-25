package anthropic

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestToolCallAccumulator_InvalidJSONSanitized(t *testing.T) {
	acc := newToolCallAccumulator()
	acc.Start(0, core.ToolCall{ID: "toolu_1", Name: "write_file"})
	acc.Append(0, `{"path":"a.html","content":"cut off`)

	call, ok := acc.Finish(0)
	if !ok {
		t.Fatal("expected tool call from Finish")
	}
	if string(call.Arguments) != "{}" || !json.Valid(call.Arguments) {
		t.Fatalf("call.Arguments = %q, want valid {}", call.Arguments)
	}
	if call.InvalidArguments == nil || !strings.Contains(call.InvalidArguments.TailSnippet, "cut off") {
		t.Fatalf("InvalidArguments = %+v", call.InvalidArguments)
	}

	// Replaying even raw invalid bytes through buildAnthropicBlocks stays valid JSON.
	blocks := buildAnthropicBlocks([]core.Part{{
		Type:     core.PartToolCall,
		ToolCall: &core.ToolCall{ID: "toolu_1", Name: "write_file", Arguments: json.RawMessage(`{"broken`)},
	}}, true)
	wire, err := json.Marshal(blocks)
	must.NoErr(t, err, "json.Marshal(blocks) failed")
	if !strings.Contains(string(wire), `"input":{}`) {
		t.Fatalf("wire = %s, want sanitized input:{}", wire)
	}
}
