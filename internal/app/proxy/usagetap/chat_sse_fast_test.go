package usagetap

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func assertChatSSEDifferential(t *testing.T, makeParser func() *Parser, events [][]byte, complete bool) {
	t.Helper()
	// Reference parser calls FeedEvent directly (bypassing SSE dispatch fast path).
	ref := makeParser()
	var wire bytes.Buffer
	for _, ev := range events {
		if len(bytes.TrimSpace(ev)) > 0 {
			ref.FeedEvent(ev)
		}
		for line := range bytes.SplitSeq(ev, []byte{'\n'}) {
			wire.WriteString("data: ")
			wire.Write(line)
			wire.WriteByte('\n')
		}
		wire.WriteByte('\n')
	}
	wantUsage := ref.Finish(complete)
	wantMeta := ref.ResponseMetadata()

	// Verify across multiple arbitrary chunk split sizes including 1-byte and odd splits.
	raw := wire.Bytes()
	for _, chunkSize := range []int{len(raw), 17, 1} {
		p := makeParser()
		if chunkSize <= 0 {
			p.Feed(raw)
		} else {
			for i := 0; i < len(raw); i += chunkSize {
				p.Feed(raw[i:min(i+chunkSize, len(raw))])
			}
		}
		gotUsage := p.Finish(complete)
		if !reflect.DeepEqual(gotUsage, wantUsage) {
			t.Fatalf("chunk=%d usage mismatch:\n got: %+v\nwant: %+v", chunkSize, gotUsage, wantUsage)
		}
		gotMeta := p.ResponseMetadata()
		if !reflect.DeepEqual(gotMeta, wantMeta) {
			t.Fatalf("chunk=%d metadata mismatch:\n got: %+v\nwant: %+v", chunkSize, gotMeta, wantMeta)
		}
	}
}

func newCopilotChatSSEParser() *Parser {
	p := New(ChatCompletions, SSE)
	p.copilot = &copilotCharge{}
	return p
}

func TestChatCompletionsSSEFastPathDifferential(t *testing.T) {
	const (
		deltaA   = `{"id":"c1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}`
		deltaB   = `{"id":"c1","model":"gpt-4o","service_tier":null,"usage":null,"choices":[{"index":0,"delta":{"content":"!"},"finish_reason":null}]}`
		terminal = `{"id":"c1","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
	)
	sixteenChoices := `{"model":"gpt-4o","choices":[` + strings.TrimSuffix(strings.Repeat(`{"index":0,"delta":{},"finish_reason":null},`, 16), ",") + `]}`
	seventeenChoices := `{"model":"gpt-4o","choices":[` + strings.TrimSuffix(strings.Repeat(`{"index":0,"delta":{},"finish_reason":null},`, 17), ",") + `]}`
	longModel := `{"model":"` + strings.Repeat("m", 129) + `","choices":[]}`
	longTier := `{"model":"gpt-4o","service_tier":"` + strings.Repeat("t", 65) + `","choices":[]}`

	tests := []struct {
		name     string
		parser   func() *Parser
		events   []string
		complete bool
	}{
		{
			name:     "standard stream with usage and done",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{deltaA, deltaB, terminal, `[DONE]`},
			complete: true,
		},
		{
			name:     "incomplete stream preserves partial state",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{deltaA, terminal},
			complete: false,
		},
		{
			name:     "service_tier consistent and null",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{`{"model":"gpt-4o","service_tier":"priority","choices":[{"index":0,"delta":{"content":"a"},"finish_reason":null}]}`, deltaB, terminal},
			complete: true,
		},
		{
			name:     "service_tier conflict sets ambiguous and persists across later deltas",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{`{"model":"gpt-4o","service_tier":"priority","choices":[]}`, `{"model":"gpt-4o","service_tier":"default","choices":[]}`, deltaA, terminal},
			complete: true,
		},
		{
			name:     "service_tier invalid types empty unsafe and oversize",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{deltaA, `{"model":"gpt-4o","service_tier":123,"choices":[]}`, `{"model":"gpt-4o","service_tier":"","choices":[]}`, `{"model":"gpt-4o","service_tier":"bad tier!","choices":[]}`, longTier, deltaA, terminal},
			complete: true,
		},
		{
			name:     "model conflict sets ambiguous and persists across later deltas",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{deltaA, `{"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"content":"x"},"finish_reason":null}]}`, `{"model":"gpt-4o-mini","choices":[]}`, terminal},
			complete: true,
		},
		{
			name:     "invalid model null number unsafe and oversize then valid delta",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{`{"model":null,"choices":[]}`, `{"model":123,"choices":[]}`, `{"model":"bad model!","choices":[]}`, longModel, deltaA, terminal},
			complete: true,
		},
		{
			name:     "empty model overwrites prior model",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{deltaA, `{"model":"","choices":[]}`, `{"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`},
			complete: true,
		},
		{
			name:     "escaped keys usage and finish_reason",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{deltaA, `{"model":"gpt-4o","choices":[{"index":0,"\u0066inish_reason":"length"}],"\u0075sage":{"prompt_tokens":7,"completion_tokens":8,"total_tokens":15}}`},
			complete: true,
		},
		{
			name:     "escaped model and service_tier values",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{`{"model":"gpt-\u0034o","service_tier":"def\u0061ult","choices":[{"index":0,"delta":{"content":"a"},"finish_reason":null}]}`, terminal},
			complete: true,
		},
		{
			name:     "duplicate top-level key marks diagnostics invalid",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{`{"model":"gpt-4o","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"a"},"finish_reason":null}]}`, terminal},
			complete: true,
		},
		{
			name:     "duplicate nested key in delta marks diagnostics invalid",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{`{"model":"gpt-4o","choices":[{"index":0,"delta":{"a":1,"a":2},"finish_reason":null}]}`, terminal},
			complete: true,
		},
		{
			name:     "duplicate finish_reason key in choice",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{`{"model":"gpt-4o","choices":[{"index":0,"finish_reason":"stop","finish_reason":null}]}`, terminal},
			complete: true,
		},
		{
			name:     "sixteen choices allowed",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{sixteenChoices, terminal},
			complete: true,
		},
		{
			name:     "seventeen choices exceeds boundedChoices",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{seventeenChoices, terminal},
			complete: true,
		},
		{
			name:     "malformed choice element and non-array choices",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{`{"model":"gpt-4o","choices":[null]}`, `{"model":"gpt-4o","choices":{}}`, terminal},
			complete: true,
		},
		{
			name:     "invalid UTF-8 inside delta content",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{`{"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"` + "\xff" + `"},"finish_reason":null}]}`, terminal},
			complete: true,
		},
		{
			name:     "api error object valid and with duplicate keys",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{deltaA, `{"error":{"message":"rate limit","type":"rate_limit_error"}}`, terminal},
			complete: true,
		},
		{
			name:     "api error object with duplicate key marks diagnostics invalid",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{deltaA, `{"error":{"message":"a","message":"b"}}`, terminal},
			complete: true,
		},
		{
			name:     "non-object events null array number and trailing garbage mark unknown",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{terminal, `null`, `[]`, `123`, `{"model":"gpt-4o","choices":[]}{}`},
			complete: true,
		},
		{
			name:     "malformed truncated JSON marks unknown",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{deltaA, `{"model":"gpt-4o"`, terminal},
			complete: true,
		},
		{
			name:     "venice cost cleared by subsequent ordinary chunk",
			parser:   func() *Parser { return ForVeniceChatCompletions("text/event-stream") },
			events:   []string{`{"model":"venice","usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3,"cost":{"usd":0.01}}}`, deltaA, `[DONE]`},
			complete: true,
		},
		{
			name:     "venice cost retained when followed only by DONE",
			parser:   func() *Parser { return ForVeniceChatCompletions("text/event-stream") },
			events:   []string{deltaA, `{"model":"gpt-4o","usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3,"cost":{"usd":0.01}}}`, `[DONE]`},
			complete: true,
		},
		{
			name:     "venice sibling cost and escaped cost key",
			parser:   func() *Parser { return ForVeniceChatCompletions("text/event-stream") },
			events:   []string{deltaA, `{"model":"gpt-4o","usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3},"\u0063ost":{"diem":0.02}}`, `[DONE]`},
			complete: true,
		},
		{
			name:     "venice post-DONE ordinary chunk clears present",
			parser:   func() *Parser { return ForVeniceChatCompletions("text/event-stream") },
			events:   []string{deltaA, `{"model":"gpt-4o","usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3,"cost":{"usd":0.01}}}`, `[DONE]`, deltaA},
			complete: true,
		},
		{
			name:     "mistral chat stream preserves zero cache miss and tier",
			parser:   func() *Parser { return ForMistralChatCompletions("text/event-stream") },
			events:   []string{deltaA, `{"model":"gpt-4o","choices":[{"index":0,"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"service_tier":"standard"}}`, `[DONE]`},
			complete: true,
		},
		{
			name:     "mistral malformed prompt_tokens_details marks unknown",
			parser:   func() *Parser { return ForMistralChatCompletions("text/event-stream") },
			events:   []string{deltaA, `{"model":"gpt-4o","usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":"bad"}}`, deltaA, `[DONE]`},
			complete: true,
		},
		{
			name:     "copilot stream observes copilot_usage and rejects post-DONE events",
			parser:   newCopilotChatSSEParser,
			events:   []string{deltaA, `{"model":"gpt-4o","copilot_usage":{"total_nano_aiu":12345},"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`, `[DONE]`, deltaA},
			complete: true,
		},
		{
			name:     "copilot null and escaped copilot_usage fallback identically",
			parser:   newCopilotChatSSEParser,
			events:   []string{deltaA, `{"model":"gpt-4o","copilot_\u0075sage":{"total_nano_aiu":999}}`, `{"model":"gpt-4o","copilot_usage":null}`, terminal, `[DONE]`},
			complete: true,
		},
		{
			name:     "large ordinary event over 4KiB still matches and releases decoder",
			parser:   func() *Parser { return New(ChatCompletions, SSE) },
			events:   []string{`{"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"` + strings.Repeat("a", 8<<10) + `"},"finish_reason":null}]}`, terminal},
			complete: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rawEvents := make([][]byte, len(tc.events))
			for i, ev := range tc.events {
				rawEvents[i] = []byte(ev)
			}
			assertChatSSEDifferential(t, tc.parser, rawEvents, tc.complete)
		})
	}
}

func TestChatCompletionsSSEFastPathReleasesLargeDecoder(t *testing.T) {
	p := New(ChatCompletions, SSE)
	large := []byte(`data: {"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"` + strings.Repeat("x", 8<<10) + `"},"finish_reason":null}]}` + "\n\n")
	p.Feed(large)
	if p.jsDec != nil {
		t.Fatal("expected large event decoder to be released")
	}
	small := []byte(`data: {"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":null}]}` + "\n\n")
	p.Feed(small)
	if p.jsDec == nil {
		t.Fatal("expected small event decoder to be reused")
	}
	p.Finish(true)
	if p.jsDec != nil {
		t.Fatal("expected Finish to release decoder")
	}
}

func FuzzChatCompletionsSSEDispatch(f *testing.F) {
	const seedUsage = `{"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"seed"},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"cost":{"usd":0.01}},"copilot_usage":{"total_nano_aiu":500}}`
	for _, data := range []string{
		`{"id":"c1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}`,
		`{"id":"c1","model":"gpt-4o","service_tier":null,"usage":null,"choices":[{"index":0,"delta":{},"finish_reason":null}]}`,
		`{"id":"c1","model":"gpt-4o","service_tier":"priority","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`,
		`{"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}`,
		`{"model":"","choices":[]}`,
		`{"model":null,"choices":[]}`,
		`{"model":"gpt-\u0034o","choices":[]}`,
		`{"\u0075sage":{"total_tokens":7}}`,
		`{"\u0063ost":{"usd":0.02}}`,
		`{"copilot_\u0075sage":{"total_nano_aiu":42}}`,
		`{"copilot_usage":null}`,
		`{"error":{"message":"err","type":"api_error"}}`,
		`{"choices":[{"index":0,"\u0066inish_reason":"stop"}]}`,
		`{"model":"gpt-4o","model":"gpt-4o","choices":[]}`,
		`{"choices":[{"finish_reason":"stop","finish_reason":null}]}`,
		`{"choices":[{"delta":{"a":1,"a":2},"finish_reason":null}]}`,
		`{"choices":[null]}`,
		`{"choices":{}}`,
		`{"usage":"bad"}`,
		`{"service_tier":123}`,
		`{"model":"gpt-4o","x":"` + "\xff" + `"}`,
		`{"model":"gpt-4o","x":"\uD800"}`,
		`{"model":"gpt-4o"}{}`,
		`{"model":"gpt-4o"`,
		"\u00a0{}\u00a0",
		" \t",
		`[DONE]`,
		`null`,
		`[]`,
	} {
		f.Add([]byte(data))
	}
	factories := []struct {
		name string
		new  func() *Parser
	}{
		{"default", func() *Parser { return New(ChatCompletions, SSE) }},
		{"venice", func() *Parser { return ForVeniceChatCompletions("text/event-stream") }},
		{"mistral", func() *Parser { return ForMistralChatCompletions("text/event-stream") }},
		{"copilot", newCopilotChatSSEParser},
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > MaxEventBytes {
			t.Skip()
		}
		for _, fac := range factories {
			for _, seeded := range []bool{false, true} {
				fast, full := fac.new(), fac.new()
				if seeded {
					for _, p := range []*Parser{fast, full} {
						p.FeedEvent([]byte(seedUsage))
					}
				}
				fast.event = bytes.Clone(data)
				fast.dispatch()
				if len(bytes.TrimSpace(data)) != 0 {
					full.FeedEvent(data)
				}
				if got, want := fast.Finish(true), full.Finish(true); !reflect.DeepEqual(got, want) {
					t.Fatalf("mode=%s seeded=%t usage mismatch:\ndispatch: %+v\nfull:     %+v\ninput:    %q", fac.name, seeded, got, want, data)
				}
				if got, want := fast.ResponseMetadata(), full.ResponseMetadata(); !reflect.DeepEqual(got, want) {
					t.Fatalf("mode=%s seeded=%t metadata mismatch:\ndispatch: %+v\nfull:     %+v\ninput:    %q", fac.name, seeded, got, want, data)
				}
			}
		}
	})
}
