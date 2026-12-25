package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestToolResultDurationSequential(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newCodeEngine()
		cases := []struct {
			name  string
			delay time.Duration
		}{
			{"success", 2 * time.Second},
			{"error", 750 * time.Millisecond},
			{"panic", 1500 * time.Millisecond},
			{"timeout", time.Second},
			{"fast", time.Microsecond},
		}
		var calls []core.ToolCall
		for _, tc := range cases {
			tool := codeTestTool{name: tc.name, run: func(context.Context, json.RawMessage) (core.ToolOutput, error) {
				time.Sleep(tc.delay)
				switch tc.name {
				case "error":
					return core.ToolOutput{}, errors.New("tool failed")
				case "panic":
					panic("tool panicked")
				case "timeout":
					return core.ToolOutput{TimedOut: true}, nil
				default:
					return core.TextOutput("ok"), nil
				}
			}}
			must.NoErr(t, e.RegisterTool(tool))
			calls = append(calls, core.ToolCall{ID: tc.name, Name: tc.name, Arguments: json.RawMessage(`{}`)})
		}
		ctx := context.Background()
		events := make(chan core.Event, len(cases))
		messages, _, err := e.executeToolCalls(ctx, calls, false, corestream.NewSender(ctx, events), false, false)
		if err != nil || len(messages) != len(cases) {
			t.Fatalf("got %d results, err = %v", len(messages), err)
		}
		close(events)
		for i, tc := range cases {
			result := messages[i].Parts[0].ToolResult
			wantError := tc.name == "error" || tc.name == "panic" || tc.name == "timeout"
			if result.ID != tc.name || result.DurationMs != tc.delay.Milliseconds() || result.IsError != wantError {
				t.Errorf("result for %s = %+v, want %v elapsed and IsError=%v", tc.name, result, tc.delay, wantError)
			}
			if event := <-events; event.Type != core.EventToolExecEnd || event.ToolCallID != tc.name || event.ToolDuration != tc.delay {
				t.Errorf("end event for %s: type=%s, ID=%s, duration=%v; want %v", tc.name, event.Type, event.ToolCallID, event.ToolDuration, tc.delay)
			}
		}
		if encoded := marshalDurationTestJSON(t, messages[len(messages)-1]); bytes.Contains(encoded, []byte(`"duration_ms"`)) {
			t.Fatalf("record serialized sub-millisecond duration: %s", encoded)
		}
	})
}

func TestToolResultDurationExcludesTerminalEventBackpressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newCodeEngine()
		const name = reliableWaitForJobsTerminalName
		must.NoErr(t, e.RegisterTool(codeTestTool{name: name, run: func(context.Context, json.RawMessage) (core.ToolOutput, error) {
			time.Sleep(2 * time.Second)
			return core.TextOutput("done"), nil
		}}))
		ctx := context.Background()
		events := make(chan core.Event)
		finished := make(chan toolCallOutcome, 1)
		go func() {
			call := core.ToolCall{ID: "wait", Name: name, Arguments: json.RawMessage(`{}`)}
			finished <- e.executeSingleToolCallOutcomeSafe(ctx, call, corestream.NewSender(ctx, events), false, false)
		}()
		time.Sleep(5 * time.Second) // The terminal send has been blocked for three seconds.
		event := <-events
		if event.Type != core.EventToolExecEnd || event.ToolDuration != 2*time.Second {
			t.Errorf("got event %s with duration %v, want tool execution end with 2s", event.Type, event.ToolDuration)
		}
		if got := (<-finished).message().Parts[0].ToolResult.DurationMs; got != 2000 {
			t.Errorf("duration_ms = %d, want 2000", got)
		}
	})
}

func TestToolResultDurationSyncBridgePersistence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := NewEngine(&inlineSyncToolProvider{inline: true}, nil)
		must.NoErr(t, e.RegisterTool(codeTestTool{name: "test_tool", run: func(context.Context, json.RawMessage) (core.ToolOutput, error) {
			time.Sleep(1200 * time.Millisecond)
			return core.TextOutput("done"), nil
		}}))
		var result *core.ToolResult
		e.SetTurnCompletedCallback(func(_ context.Context, _ int, messages []core.Message, _ core.TurnMetrics) error {
			for _, msg := range messages {
				for _, part := range msg.Parts {
					if part.ToolResult != nil && part.ToolResult.ID == "sync-1" {
						result = part.ToolResult
					}
				}
			}
			return nil
		})
		req := core.Request{Messages: []core.Message{core.UserText("use tool")}, Tools: e.Tools().AllSpecs()}
		must.NoErr(t, e.runLoop(context.Background(), req, corestream.Sender{}))
		if result == nil || result.DurationMs != 1200 {
			t.Fatalf("persisted sync result = %+v, want duration_ms=1200", result)
		}
	})
}

func TestToolResultDurationNestedAudit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newCodeEngine()
		must.NoErr(t, e.RegisterTool(codeTestTool{name: "hold", run: func(context.Context, json.RawMessage) (core.ToolOutput, error) {
			time.Sleep(3 * time.Second)
			return core.TextOutput("ok"), nil
		}}))
		cell := admitTestCell(t, e)
		must.NoErr(t, must.ErrOf(cell.Call(context.Background(), "hold", json.RawMessage(`{}`))))
		audit := cell.Outcomes()
		if len(audit) != 1 || audit[0].DurationMs != 3000 {
			t.Fatalf("nested audit = %+v, want 3000 ms", audit)
		}
		envelope := core.CodeModeEnvelopeFor(core.CodeModeCallResult{Calls: audit}, "parent")
		if envelope.Calls[0].DurationMs != 0 || audit[0].DurationMs != 3000 {
			t.Fatal("nested timing belongs only to the saved audit")
		}
	})
}

func TestToolResultDurationPersistenceAndProviderProjection(t *testing.T) {
	message := core.ToolResultMessage("call", "wait", "done", nil)
	message.Parts[0].ToolResult.DurationMs = 3500
	message.Parts[0].ToolResult.ChildCalls = []core.CodeModeCallOutcome{{ID: "child", DurationMs: 2000}}
	projected := ProjectProviderMessages([]core.Message{message}, false, false)
	if raw := marshalDurationTestJSON(t, projected); bytes.Contains(raw, []byte(`"duration_ms"`)) {
		t.Fatalf("provider messages include invocation duration: %s", raw)
	}
	var saved core.Message
	must.NoErr(t, json.Unmarshal(marshalDurationTestJSON(t, message), &saved))
	if got := saved.Parts[0].ToolResult; got.DurationMs != 3500 || len(got.ChildCalls) != 1 || got.ChildCalls[0].DurationMs != 2000 {
		t.Fatalf("lost timing in transcript round trip: %+v", got)
	}
}

func marshalDurationTestJSON(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	must.NoErr(t, err)
	return encoded
}
