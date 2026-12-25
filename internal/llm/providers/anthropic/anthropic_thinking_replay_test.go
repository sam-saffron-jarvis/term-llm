package anthropic

import (
	"encoding/json"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func replayTestEnvelope(t *testing.T) string {
	t.Helper()
	var r anthropicReplayRecorder
	r.start(0, anthropicResponseBlock{Type: "thinking"})
	r.delta(0, anthropicDelta{Type: "thinking_delta", Thinking: "first"})
	r.delta(0, anthropicDelta{Type: "signature_delta", Signature: "sig-a"})
	r.start(1, anthropicResponseBlock{Type: "text"})
	r.delta(1, anthropicDelta{Type: "text_delta", Text: "héllo "})
	r.start(2, anthropicResponseBlock{Type: "thinking"})
	r.delta(2, anthropicDelta{Type: "signature_delta", Signature: "sig-b"})
	r.start(3, anthropicResponseBlock{Type: "redacted_thinking", Data: "opaque"})
	r.start(4, anthropicResponseBlock{Type: "text", Text: "world"})
	r.start(5, anthropicResponseBlock{Type: "tool_use", ID: "call_1"})
	envelope, ok := r.envelope()
	if !ok {
		t.Fatal("no envelope for a response with thinking")
	}
	return envelope
}

func TestAnthropicReplayLayout(t *testing.T) {
	envelope := replayTestEnvelope(t)
	call := func(id string) core.Part {
		return core.Part{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: id, Name: "run", Arguments: json.RawMessage(`{}`)}}
	}
	text := func(text, encrypted string) core.Part {
		return core.Part{Type: core.PartText, Text: text, ReasoningContent: "first", ReasoningEncryptedContent: encrypted}
	}
	const (
		thinkA = `{"type":"thinking","signature":"sig-a","thinking":"first"}`
		thinkB = `{"type":"thinking","signature":"sig-b","thinking":""}`
		redact = `{"type":"redacted_thinking","data":"opaque"}`
		tool   = `{"type":"tool_use","id":"call_1","name":"run","input":{}}`
	)
	for _, tc := range []struct {
		name  string
		parts []core.Part
		want  string
	}{
		{"exact", []core.Part{text("héllo world", envelope), call("call_1")},
			`[` + thinkA + `,{"type":"text","text":"héllo "},` + thinkB + `,` + redact + `,{"type":"text","text":"world"},` + tool + `]`},
		{"edited text keeps every thinking block in order", []core.Part{text("edited", envelope), call("call_1")},
			`[` + thinkA + `,` + thinkB + `,` + redact + `,{"type":"text","text":"edited"},` + tool + `]`},
		{"dropped tool call", []core.Part{text("héllo world", envelope)},
			`[` + thinkA + `,` + thinkB + `,` + redact + `,{"type":"text","text":"héllo world"}]`},
		{"undecodable layout is never sent as a signature", []core.Part{text("hi", anthropicReplayPrefix+"{"), call("call_1")},
			`[{"type":"text","text":"hi"},` + tool + `]`},
		{"bare signature from an older session", []core.Part{text("hi", "sig-a"), call("call_1")},
			`[` + thinkA + `,{"type":"text","text":"hi"},` + tool + `]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replay, found := anthropicReplayFromParts(tc.parts)
			got, err := json.Marshal(buildAnthropicAssistantBlocks(tc.parts, replay.Blocks, found))
			must.NoErr(t, err)
			if string(got) != tc.want {
				t.Fatalf("blocks:\n got %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestAnthropicReplayEnvelopeRequiresThinking(t *testing.T) {
	var r anthropicReplayRecorder
	r.start(0, anthropicResponseBlock{Type: "text", Text: "hi"})
	if envelope, ok := r.envelope(); ok {
		t.Fatalf("unexpected envelope %q", envelope)
	}
}

func TestApplyAnthropicThinkingDefaults(t *testing.T) {
	withAnthropicCache(t, nil)
	const (
		bound   = `{"type":"adaptive","display":"summarized","block_binding":{"prefix_mismatch_behavior":"drop_block"}}`
		summary = `{"type":"adaptive","display":"summarized"}`
	)
	adaptive := &anthropicThinking{Type: "adaptive"}
	for _, tc := range []struct {
		model    string
		thinking *anthropicThinking
		want     string
	}{
		{"claude-opus-5-6", nil, bound},
		{"claude-opus-5-6", adaptive, bound},
		{"claude-opus-5-6", &anthropicThinking{Type: "enabled", BudgetTokens: 1024}, `{"type":"enabled","budget_tokens":1024}`},
		{"claude-opus-5-5", nil, bound},
		{"claude-haiku-5-5", nil, bound},
		{"claude-fable-5-1", nil, bound},
		{"global.anthropic.claude-opus-5-6", nil, bound},
		{"claude-sonnet-6", nil, bound},
		{"claude-fable-5", nil, summary},
		{"claude-opus-5", nil, summary},
		{"claude-opus-4-8", nil, `null`}, // thinking is off unless requested
		{"claude-opus-4-7", adaptive, summary},
		{"claude-sonnet-4-6", nil, `null`},
		{"claude-sonnet-4-6", adaptive, `{"type":"adaptive"}`}, // summarized by default
		{"claude-haiku-4-5-20251001", nil, `null`},
		{"minimax-m2", nil, `null`},
	} {
		params := &anthropicMessagesRequest{Model: tc.model}
		if tc.thinking != nil {
			thinking := *tc.thinking
			params.Thinking = &thinking
		}
		var call anthropicCall
		applyAnthropicThinkingDefaults(params, &call)
		got, err := json.Marshal(params.Thinking)
		must.NoErr(t, err)
		if string(got) != tc.want || (len(call.betas) == 1) != (tc.want == bound) {
			t.Errorf("%s (%+v): thinking=%s betas=%v, want %s", tc.model, tc.thinking, got, call.betas, tc.want)
		}
	}
}
