package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type recoveryExecLog struct {
	mu      sync.Mutex
	entries []string
}

type recoveryLogTool struct {
	name string
	log  *recoveryExecLog
}

func (t *recoveryLogTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: t.name, Description: t.name, Schema: map[string]any{"type": "object"}}
}

func (t *recoveryLogTool) Execute(_ context.Context, args json.RawMessage) (core.ToolOutput, error) {
	receipt := t.name + ":" + string(args)
	t.log.mu.Lock()
	t.log.entries = append(t.log.entries, receipt)
	t.log.mu.Unlock()
	return core.TextOutput(receipt), nil
}

func (t *recoveryLogTool) Preview(json.RawMessage) string { return "" }

func recMessageToolRefs(msgs []core.Message) (callIDs, resIDs, callNames, resNames, resContents []string) {
	for _, msg := range msgs {
		for _, p := range msg.Parts {
			if p.ToolCall != nil {
				callIDs, callNames = append(callIDs, p.ToolCall.ID), append(callNames, p.ToolCall.Name)
			}
			if p.ToolResult != nil {
				resIDs = append(resIDs, p.ToolResult.ID)
				resNames = append(resNames, p.ToolResult.Name)
				resContents = append(resContents, core.ToolResultTextContent(p.ToolResult))
			}
		}
	}
	return callIDs, resIDs, callNames, resNames, resContents
}

func TestEngineRecoveryBatchIdentity(t *testing.T) {
	t.Parallel()

	type turnSpec struct {
		events []core.Event
		err    error
	}
	const secret1, secret2 = "SECRET_ARG_ONE", "SECRET_ARG_TWO"
	callEv := func(id, name, args string) core.Event {
		c := core.ToolCall{ID: id, Name: name, Arguments: json.RawMessage(args)}
		return core.Event{Type: core.EventToolCall, ToolCallID: id, ToolName: name, Tool: &c}
	}
	invalidEv := func(id, name, raw string) core.Event {
		c := makeInvalidToolCall(id, name, raw, false, "")
		return core.Event{Type: core.EventToolCall, ToolCallID: id, ToolName: name, Tool: &c}
	}
	replayEv := func(raw string) core.Event {
		return core.Event{Type: core.EventProviderReplay, ProviderReplay: &core.ProviderReplayItem{Raw: json.RawMessage(raw)}}
	}
	eofErr := func(msg string) error {
		return &corestream.StreamIncompleteError{Transport: "ws", Terminal: "response.completed", Err: errors.New(msg)}
	}
	eof := func(ev ...core.Event) turnSpec { return turnSpec{events: ev, err: eofErr("eof")} }
	done := turnSpec{events: []core.Event{{Type: core.EventTextDelta, Text: "ok"}, {Type: core.EventDone}}}
	replayErr := eofErr("second disconnect")

	tests := []struct {
		name, wantConflictID string
		toolMap              map[string]string
		tools                []core.ToolSpec
		turns                []turnSpec
		wantExec, wantIDs    []string
		wantNames            []string
		wantRetries          int
		wantErr              error
		checkReplay          bool
	}{
		{
			name:     "overlap_skips_recovered_call",
			turns:    []turnSpec{eof(callEv("call-1", "tool_a", `{"n":1}`)), eof(callEv("call-1", "tool_a", `{"n":1}`), callEv("call-2", "tool_b", `{"n":2}`)), done},
			wantExec: []string{`tool_a:{"n":1}`, `tool_b:{"n":2}`}, wantIDs: []string{"call-1", "call-2"}, wantRetries: 2,
		},
		{
			name: "overlap_survives_normal_advance_and_order",
			turns: []turnSpec{
				eof(callEv("call-1", "tool_a", `{"s":"a"}`)),
				{events: []core.Event{callEv("call-n", "tool_b", `{"s":"n"}`), {Type: core.EventDone}}},
				eof(callEv("call-2", "tool_b", `{"s":"b"}`), callEv("call-1", "tool_a", `{"s":"a"}`), callEv("call-3", "tool_a", `{"s":"c"}`)),
				done,
			},
			wantExec: []string{`tool_a:{"s":"a"}`, `tool_b:{"s":"n"}`, `tool_b:{"s":"b"}`, `tool_a:{"s":"c"}`}, wantIDs: []string{"call-1", "call-n", "call-2", "call-3"}, wantRetries: 2,
		},
		{
			name:     "pure_identical_replay_returns_original_error",
			turns:    []turnSpec{eof(callEv("call-1", "tool_a", `{"n":1}`)), {events: []core.Event{callEv(" call-1 ", "tool_a", `{"n":1}`), callEv("call-1", "tool_a", `{"n":1}`)}, err: replayErr}},
			wantExec: []string{`tool_a:{"n":1}`}, wantIDs: []string{"call-1"}, wantRetries: 1, wantErr: replayErr,
		},
		{
			name:     "mixed_registered_and_unregistered_replay_returns_original_error",
			turns:    []turnSpec{eof(callEv("call-1", "tool_a", `{"n":1}`), callEv("call-u", "unregistered_u", `{"u":1}`)), {events: []core.Event{callEv("call-1", "tool_a", `{"n":1}`), callEv("call-u", "unregistered_u", `{"u":1}`)}, err: replayErr}},
			wantExec: []string{`tool_a:{"n":1}`}, wantIDs: []string{"call-1"}, wantRetries: 1, wantErr: replayErr,
		},
		{
			name:     "single_batch_identical_dupes_deduped",
			turns:    []turnSpec{eof(callEv("call-1", "tool_a", `{"n":1}`), callEv(" call-1 ", "tool_a", `{"n":1}`), callEv("call-2", "tool_b", `{"n":2}`)), done},
			wantExec: []string{`tool_a:{"n":1}`, `tool_b:{"n":2}`}, wantIDs: []string{"call-1", "call-2"}, wantRetries: 1,
		},
		{
			name:     "conflict_reused_id_different_tool",
			turns:    []turnSpec{eof(callEv("call-1", "tool_a", `{"s":"`+secret1+`"}`)), eof(callEv("call-1", "tool_b", `{"s":"`+secret1+`"}`))},
			wantExec: []string{`tool_a:{"s":"` + secret1 + `"}`}, wantIDs: []string{"call-1"}, wantRetries: 1, wantConflictID: "call-1",
		},
		{
			name:     "conflict_fresh_precedes_cross_turn_args",
			turns:    []turnSpec{eof(callEv("call-1", "tool_a", `{"s":"`+secret1+`"}`)), eof(callEv("call-2", "tool_b", `{"f":1}`), callEv("call-1", "tool_a", `{"s":"`+secret2+`"}`))},
			wantExec: []string{`tool_a:{"s":"` + secret1 + `"}`}, wantIDs: []string{"call-1"}, wantRetries: 1, wantConflictID: "call-1",
		},
		{
			name:           "conflict_fresh_precedes_same_batch_dup",
			turns:          []turnSpec{eof(callEv("call-2", "tool_b", `{"f":1}`), callEv("call-1", "tool_a", `{"s":"`+secret1+`"}`), callEv(" call-1 ", "tool_a", `{"s":"`+secret2+`"}`))},
			wantConflictID: "call-1",
		},
		{
			name:    "trimmed_id_and_tool_map_overlap",
			toolMap: map[string]string{"AliasA": "tool_a", "AliasB": "tool_b"}, tools: []core.ToolSpec{{Name: "AliasA"}, {Name: "AliasB"}},
			turns:    []turnSpec{eof(callEv(" call-1 ", "AliasA", `{"n":1}`)), eof(callEv("call-1", "AliasA", `{"n":1}`), callEv(" call-2 ", "AliasB", `{"n":2}`)), done},
			wantExec: []string{`tool_a:{"n":1}`, `tool_b:{"n":2}`}, wantIDs: []string{" call-1 ", " call-2 "}, wantNames: []string{"AliasA", "AliasB"}, wantRetries: 2,
		},
		{
			name:     "invalid_args_overlap",
			turns:    []turnSpec{eof(invalidEv("call-bad", "tool_a", `{"x":"broken`)), eof(invalidEv("call-bad", "tool_a", `{"x":"broken`), callEv("call-good", "tool_b", `{"ok":1}`)), done},
			wantExec: []string{`tool_b:{"ok":1}`}, wantIDs: []string{"call-bad", "call-good"}, wantRetries: 2,
		},
		{
			name:    "invalid_args_conflicts_with_valid_empty_object",
			turns:   []turnSpec{eof(invalidEv("call-bad", "tool_a", `{"s":"`+secret1)), eof(callEv("call-bad", "tool_a", `{}`))},
			wantIDs: []string{"call-bad"}, wantRetries: 1, wantConflictID: "call-bad",
		},
		{
			name: "provider_replay_drops_only_skipped_function_call",
			turns: []turnSpec{
				eof(callEv("call-1", "tool_a", `{"n":1}`), replayEv(`{"type":"function_call","call_id":"call-1","name":"tool_a","arguments":"{\"n\":1}"}`)),
				eof(
					replayEv(`{"type":"reasoning","id":"rs_1"}`),
					replayEv(`{"type":"web_search_call","call_id":"call-1"}`),
					callEv("call-1", "tool_a", `{"n":1}`),
					replayEv(`{"type":"function_call","call_id":"call-1","name":"tool_a","arguments":"{\"n\":1}"}`),
					callEv("call-2", "tool_b", `{"n":2}`),
					replayEv(`{"type":"function_call","call_id":"call-2","name":"tool_b","arguments":"{\"n\":2}"}`),
				),
				done,
			},
			wantExec: []string{`tool_a:{"n":1}`, `tool_b:{"n":2}`}, wantIDs: []string{"call-1", "call-2"}, wantRetries: 2, checkReplay: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			log := &recoveryExecLog{}
			toolA, toolB := &recoveryLogTool{name: "tool_a", log: log}, &recoveryLogTool{name: "tool_b", log: log}
			reg := NewToolRegistry()
			reg.Register(toolA)
			reg.Register(toolB)

			provider := newLifecycleProvider(func(_ context.Context, call int, _ core.Request) (core.Stream, error) {
				if call >= len(tc.turns) {
					return nil, errors.New("unexpected provider call")
				}
				if tc.turns[call].err != nil {
					return &errAfterEventsStream{events: tc.turns[call].events, err: tc.turns[call].err}, nil
				}
				return &sliceStream{events: tc.turns[call].events}, nil
			})
			e := NewEngine(provider, reg)
			var responses, journalMsgs []core.Message
			e.SetResponseCompletedCallback(func(_ context.Context, _ int, msg core.Message, _ core.TurnMetrics) error {
				responses = append(responses, msg)
				return nil
			})
			e.SetTurnCompletedCallback(func(_ context.Context, _ int, msgs []core.Message, _ core.TurnMetrics) error {
				journalMsgs = append(journalMsgs, msgs...)
				return nil
			})

			tools := tc.tools
			if len(tools) == 0 {
				tools = []core.ToolSpec{toolA.Spec(), toolB.Spec()}
			}
			stream, err := e.Stream(context.Background(), core.Request{
				Messages: []core.Message{core.UserText("go")}, Tools: tools, ToolMap: tc.toolMap, MaxTurns: 8,
			})
			must.NoErr(t, err, "Stream() error")
			defer stream.Close()

			var retries int
			var execStarts, execEnds []string
			var streamErr error
			var text strings.Builder
			for ev, recvErr := stream.Recv(); recvErr != io.EOF; ev, recvErr = stream.Recv() {
				if recvErr != nil {
					streamErr = recvErr
					break
				}
				switch ev.Type {
				case core.EventRetry:
					retries++
				case core.EventToolExecStart:
					execStarts = append(execStarts, ev.ToolCallID)
				case core.EventToolExecEnd:
					execEnds = append(execEnds, ev.ToolCallID)
				case core.EventTextDelta:
					text.WriteString(ev.Text)
				case core.EventError:
					streamErr = ev.Err
				}
			}

			switch {
			case tc.wantErr != nil:
				if !errors.Is(streamErr, tc.wantErr) {
					t.Fatalf("streamErr = %v, want %v", streamErr, tc.wantErr)
				}
			case tc.wantConflictID != "":
				if streamErr == nil || !strings.Contains(streamErr.Error(), "conflict") || !strings.Contains(streamErr.Error(), tc.wantConflictID) {
					t.Fatalf("streamErr = %v, want conflict mentioning %q", streamErr, tc.wantConflictID)
				}
				if strings.Contains(streamErr.Error(), secret1) || strings.Contains(streamErr.Error(), secret2) {
					t.Fatalf("conflict error leaked arguments: %v", streamErr)
				}
			default:
				if streamErr != nil || text.String() != "ok" {
					t.Fatalf("streamErr=%v text=%q", streamErr, text.String())
				}
			}

			log.mu.Lock()
			gotExec := append([]string(nil), log.entries...)
			log.mu.Unlock()
			respCalls, _, _, _, _ := recMessageToolRefs(responses)
			journalCalls, journalRes, _, _, journalResContents := recMessageToolRefs(journalMsgs)
			if !slices.Equal(gotExec, tc.wantExec) || !slices.Equal(execStarts, tc.wantIDs) || !slices.Equal(execEnds, tc.wantIDs) ||
				!slices.Equal(respCalls, tc.wantIDs) || len(journalCalls) != 0 || !slices.Equal(journalRes, tc.wantIDs) || retries != tc.wantRetries {
				t.Fatalf("exec=%v starts=%v ends=%v resp=%v jCalls=%v res=%v retries=%d; want exec=%v ids=%v retries=%d",
					gotExec, execStarts, execEnds, respCalls, journalCalls, journalRes, retries, tc.wantExec, tc.wantIDs, tc.wantRetries)
			}
			if len(tc.wantExec) == len(tc.wantIDs) && !slices.Equal(journalResContents, tc.wantExec) {
				t.Fatalf("journal result contents = %v, want %v", journalResContents, tc.wantExec)
			}
			if tc.wantErr == nil && tc.wantConflictID == "" {
				reqCalls, reqRes, reqCallNames, reqResNames, reqResContents := recMessageToolRefs(provider.calls[len(provider.calls)-1].Messages)
				if !slices.Equal(reqCalls, tc.wantIDs) || !slices.Equal(reqRes, tc.wantIDs) {
					t.Fatalf("final request calls=%v results=%v, want %v", reqCalls, reqRes, tc.wantIDs)
				}
				if len(tc.wantExec) == len(tc.wantIDs) && !slices.Equal(reqResContents, tc.wantExec) {
					t.Fatalf("final request result contents = %v, want %v", reqResContents, tc.wantExec)
				}
				if len(tc.wantNames) > 0 && (!slices.Equal(reqCallNames, tc.wantNames) || !slices.Equal(reqResNames, tc.wantNames)) {
					t.Fatalf("mapped names calls=%v results=%v, want %v", reqCallNames, reqResNames, tc.wantNames)
				}
				if tc.checkReplay {
					var raws []string
					for _, p := range responses[1].Parts {
						if p.ProviderReplay != nil {
							raws = append(raws, string(p.ProviderReplay.Raw))
						}
					}
					joined := strings.Join(raws, "\n")
					if strings.Contains(joined, `"type":"function_call","call_id":"call-1"`) ||
						!strings.Contains(joined, `"rs_1"`) || !strings.Contains(joined, `"web_search_call"`) || !strings.Contains(joined, `"call-2"`) {
						t.Fatalf("unexpected second replay parts: %v", raws)
					}
				}
			}
		})
	}
}
