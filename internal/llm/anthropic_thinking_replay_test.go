package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/providers/anthropic"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type thinkingReplayTool struct{}

func (thinkingReplayTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "lookup", Description: "Look up", Schema: map[string]any{"type": "object"}}
}
func (thinkingReplayTool) Execute(context.Context, json.RawMessage) (core.ToolOutput, error) {
	return core.TextOutput("found"), nil
}
func (thinkingReplayTool) Preview(json.RawMessage) string { return "" }

// A response with several thinking blocks must be replayed block for block,
// both inside the tool loop and from persisted history; preserved-thinking
// models reject a turn whose earlier thinking block is missing.
func TestAnthropicInterleavedThinkingReplaysExactly(t *testing.T) {
	const interleaved = `[
		{"type":"thinking","thinking":"plan","signature":"sig-a"},
		{"type":"text","text":"Checking."},
		{"type":"thinking","thinking":"look it up","signature":"sig-b"},
		{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}]`
	const final = `[{"type":"thinking","thinking":"done","signature":"sig-c"},{"type":"text","text":"Answer."}]`
	type wireRequest struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []any  `json:"content"`
		} `json:"messages"`
		Thinking any `json:"thinking"`
	}
	var requests []wireRequest
	var betas []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var req wireRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		requests = append(requests, req)
		betas = append(betas, r.Header.Get("Anthropic-Beta"))
		content := final
		if len(requests) == 1 {
			content = interleaved
		}
		var blocks []json.RawMessage
		if err := json.Unmarshal([]byte(content), &blocks); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{}}\n\n")
		for i, block := range blocks {
			fmt.Fprintf(w, "data: {\"type\":\"content_block_start\",\"index\":%d,\"content_block\":%s}\n\n", i, compactJSON(t, block))
			fmt.Fprintf(w, "data: {\"type\":\"content_block_stop\",\"index\":%d}\n\n", i)
		}
		fmt.Fprint(w, "data: {\"type\":\"message_stop\"}\n\n")
	}))
	defer server.Close()

	provider, err := anthropic.NewAnthropicProviderWithOptions("key", "claude-opus-5-6", anthropic.AnthropicCredAPIKey, anthropic.AnthropicProviderOptions{BaseURL: server.URL})
	must.NoErr(t, err)
	e := engine.NewEngine(provider, nil)
	must.NoErr(t, e.RegisterTool(thinkingReplayTool{}))
	history := []core.Message{core.UserText("question")}
	e.SetTurnCompletedCallback(func(_ context.Context, _ int, messages []core.Message, _ core.TurnMetrics) error {
		history = append(history, messages...)
		return nil
	})
	run := func() {
		t.Helper()
		stream, err := e.Stream(context.Background(), core.Request{Messages: history, Tools: []core.ToolSpec{thinkingReplayTool{}.Spec()}, MaxTurns: 3})
		must.NoErr(t, err)
		defer stream.Close()
		for {
			ev, err := stream.Recv()
			if err == io.EOF {
				return
			}
			must.NoErr(t, err)
			if ev.Type == core.EventError {
				t.Fatal(ev.Err)
			}
		}
	}
	run()
	if got, want := history[1].Parts[0].ReasoningContent, "plan\n\nlook it up"; got != want {
		t.Fatalf("displayed reasoning = %q, want %q", got, want)
	}
	// Persisted sessions store parts as JSON.
	data, err := json.Marshal(append(history, core.UserText("follow up")))
	must.NoErr(t, err)
	history = nil
	must.NoErr(t, json.Unmarshal(data, &history))
	run()

	if len(requests) != 3 {
		t.Fatalf("got %d requests, want 3", len(requests))
	}
	assertContent := func(request, message int, want string) {
		t.Helper()
		if message >= len(requests[request].Messages) {
			t.Fatalf("request %d has %d messages", request, len(requests[request].Messages))
		}
		got, _ := json.Marshal(requests[request].Messages[message].Content)
		var value any
		must.NoErr(t, json.Unmarshal([]byte(want), &value))
		if wantJSON, _ := json.Marshal(value); string(got) != string(wantJSON) {
			t.Fatalf("request %d message %d:\n got %s\nwant %s", request, message, got, wantJSON)
		}
	}
	assertContent(1, 1, interleaved)
	assertContent(2, 1, interleaved)
	assertContent(2, 3, final)
	for i, req := range requests {
		thinking, _ := json.Marshal(req.Thinking)
		if want := `{"block_binding":{"prefix_mismatch_behavior":"drop_block"},"display":"summarized","type":"adaptive"}`; string(thinking) != want {
			t.Fatalf("request %d thinking = %s, want %s", i, thinking, want)
		}
		if betas[i] != "thinking-binding-controls-2026-08-01" {
			t.Fatalf("request %d betas = %q", i, betas[i])
		}
	}
}

func compactJSON(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	data, err := json.Marshal(raw)
	must.NoErr(t, err)
	return string(data)
}
