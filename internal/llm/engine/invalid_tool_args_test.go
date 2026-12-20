package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/llm/providers/responses"
)

type recordingWriteTool struct {
	calls atomic.Int32
	last  string
}

func (w *recordingWriteTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        "write_file",
		Description: "write a file",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    map[string]any{"type": "string"},
				"content": map[string]any{"type": "string"},
			},
			"required": []string{"path", "content"},
		},
	}
}

func (w *recordingWriteTool) Preview(args json.RawMessage) string {
	var a struct {
		Path string `json:"path"`
	}
	if json.Unmarshal(args, &a) == nil && a.Path != "" {
		return a.Path
	}
	return ""
}

func (w *recordingWriteTool) Execute(_ context.Context, args json.RawMessage) (core.ToolOutput, error) {
	w.calls.Add(1)
	var a struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return core.ToolOutput{}, err
	}
	w.last = a.Path + ":" + a.Content
	return core.TextOutput("wrote " + a.Path), nil
}

func makeInvalidToolCall(id, name, raw string, truncated bool, reason string) core.ToolCall {
	args, invalid := core.SanitizeToolArguments(raw, false, truncated, reason)
	return core.ToolCall{
		ID:               id,
		Name:             name,
		Arguments:        args,
		InvalidArguments: invalid,
	}
}

func TestInvalidToolArgsRecovery_ContinuesToSuccessfulRetry(t *testing.T) {
	hugePayload := `{"path":"report.html","content":"` + strings.Repeat("<p>row</p>", 2000) + `<div>cut-here`
	invalidCall := makeInvalidToolCall("call_bad", "write_file", hugePayload, true, "max_output_tokens")
	validCall := core.ToolCall{
		ID:        "call_good",
		Name:      "write_file",
		Arguments: json.RawMessage(`{"path":"report.html","content":"<h1>Small</h1>"}`),
	}

	p := mockprovider.NewMockProvider("test").
		AddTurn(mockprovider.MockTurn{ToolCalls: []core.ToolCall{invalidCall}}).
		AddTurn(mockprovider.MockTurn{ToolCalls: []core.ToolCall{validCall}}).
		AddTextResponse("Wrote report.html in chunks.")

	e := NewEngine(p, nil)
	writeTool := &recordingWriteTool{}
	if err := e.RegisterTool(writeTool); err != nil {
		t.Fatal(err)
	}

	var persisted []core.Message
	e.SetTurnCompletedCallback(func(_ context.Context, _ int, msgs []core.Message, _ core.TurnMetrics) error {
		persisted = append(persisted, msgs...)
		return nil
	})

	st, err := e.Stream(t.Context(), core.Request{
		Messages: []core.Message{core.UserText("write report.html")},
		Tools:    []core.ToolSpec{writeTool.Spec()},
		MaxTurns: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var events []core.Event
	drainLifecycleEvents(t, st, &events)

	if got := writeTool.calls.Load(); got != 1 {
		t.Fatalf("write_file executed %d times, want 1 (invalid call must NOT execute)", got)
	}
	if writeTool.last != "report.html:<h1>Small</h1>" {
		t.Fatalf("writeTool.last = %q", writeTool.last)
	}
	if visibleLifecycleText(events) != "Wrote report.html in chunks." {
		t.Fatalf("final text = %q", visibleLifecycleText(events))
	}

	// Verify persisted assistant/tool messages serialize cleanly as valid JSON.
	for i, msg := range persisted {
		if _, err := json.Marshal(msg.Parts); err != nil {
			t.Fatalf("persisted message %d failed json.Marshal: %v", i, err)
		}
	}

	// Verify the corrective tool result sent to the model on turn 2.
	reqs := p.RecordedRequests()
	if len(reqs) != 3 {
		t.Fatalf("provider requests = %d, want 3", len(reqs))
	}
	var corrective string
	for _, msg := range reqs[1].Messages {
		if msg.Role == core.RoleAssistant {
			for _, part := range msg.Parts {
				if part.Type == core.PartToolCall && part.ToolCall != nil {
					if string(part.ToolCall.Arguments) != "{}" || !json.Valid(part.ToolCall.Arguments) {
						t.Fatalf("replayed invalid call arguments = %q, want {}", part.ToolCall.Arguments)
					}
				}
			}
		}
		if msg.Role == core.RoleTool && len(msg.Parts) > 0 && msg.Parts[0].ToolResult != nil {
			res := msg.Parts[0].ToolResult
			if res.ID == "call_bad" {
				if !res.IsError {
					t.Fatal("expected corrective tool result to have IsError=true")
				}
				corrective = res.Content
			}
		}
	}
	for _, want := range []string{
		"write_file",
		"NOT executed",
		"max_output_tokens",
		"cut-here",
		"split it into smaller pieces",
	} {
		if !strings.Contains(corrective, want) {
			t.Errorf("corrective tool result missing %q:\n%s", want, corrective)
		}
	}
	if len(corrective) > 1500 {
		t.Fatalf("corrective message should stay compact, got %d bytes", len(corrective))
	}
}

func TestInvalidToolArgsRecovery_MixedBatchPreservesOrder(t *testing.T) {
	bad := makeInvalidToolCall("call_1", "write_file", `{"content":"broken`, false, "")
	good := core.ToolCall{
		ID:        "call_2",
		Name:      "write_file",
		Arguments: json.RawMessage(`{"path":"ok.txt","content":"ok"}`),
	}
	p := mockprovider.NewMockProvider("test").
		AddTurn(mockprovider.MockTurn{ToolCalls: []core.ToolCall{bad, good}}).
		AddTextResponse("Recovered.")

	e := NewEngine(p, nil)
	writeTool := &recordingWriteTool{}
	if err := e.RegisterTool(writeTool); err != nil {
		t.Fatal(err)
	}
	st, err := e.Stream(t.Context(), core.Request{
		Messages:          []core.Message{core.UserText("go")},
		Tools:             []core.ToolSpec{writeTool.Spec()},
		ParallelToolCalls: true,
		MaxTurns:          3,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var events []core.Event
	drainLifecycleEvents(t, st, &events)

	if writeTool.calls.Load() != 1 {
		t.Fatalf("executions = %d, want 1", writeTool.calls.Load())
	}
	reqs := p.RecordedRequests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	// Expect [user, assistant(call_1, call_2), tool(call_1 error), tool(call_2 ok)]
	msgs := reqs[1].Messages
	if len(msgs) != 4 {
		t.Fatalf("len(msgs) = %d, want 4", len(msgs))
	}
	r1, r2 := msgs[2].Parts[0].ToolResult, msgs[3].Parts[0].ToolResult
	if r1.ID != "call_1" || !r1.IsError || r2.ID != "call_2" || r2.IsError || r2.Content != "wrote ok.txt" {
		t.Fatalf("unexpected mixed batch results: r1=%+v r2=%+v", r1, r2)
	}
}

func TestInvalidToolArgsLoopGuard(t *testing.T) {
	bad1 := makeInvalidToolCall("c1", "write_file", `{"broken":1`, false, "")
	bad2 := makeInvalidToolCall("c2", "write_file", `{"broken":2`, false, "")
	bad3 := makeInvalidToolCall("c3", "write_file", `{"broken":3`, false, "")
	bad4 := makeInvalidToolCall("c4", "write_file", `{"broken":4`, false, "")

	p := mockprovider.NewMockProvider("test").
		AddTurn(mockprovider.MockTurn{ToolCalls: []core.ToolCall{bad1}}).
		AddTurn(mockprovider.MockTurn{ToolCalls: []core.ToolCall{bad2}}).
		AddTurn(mockprovider.MockTurn{ToolCalls: []core.ToolCall{bad3}}).
		AddTurn(mockprovider.MockTurn{ToolCalls: []core.ToolCall{bad4}})

	e := NewEngine(p, nil)
	writeTool := &recordingWriteTool{}
	if err := e.RegisterTool(writeTool); err != nil {
		t.Fatal(err)
	}

	var persisted []core.Message
	e.SetTurnCompletedCallback(func(_ context.Context, _ int, msgs []core.Message, _ core.TurnMetrics) error {
		persisted = append(persisted, msgs...)
		return nil
	})

	st, err := e.Stream(t.Context(), core.Request{
		Messages: []core.Message{core.UserText("loop")},
		Tools:    []core.ToolSpec{writeTool.Spec()},
		MaxTurns: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	gotErr := drainStreamErr(t, st)
	if !IsInvalidToolArgsLoopError(gotErr) {
		t.Fatalf("expected InvalidToolArgsLoopError, got %T: %v", gotErr, gotErr)
	}
	var loopErr *InvalidToolArgsLoopError
	if !errors.As(gotErr, &loopErr) || loopErr.ConsecutiveTurns != 3 || loopErr.LastToolName != "write_file" {
		t.Fatalf("loopErr = %+v", loopErr)
	}
	if len(p.RecordedRequests()) != 3 {
		t.Fatalf("provider requests = %d, want 3", len(p.RecordedRequests()))
	}
	if writeTool.calls.Load() != 0 {
		t.Fatalf("write_file executed %d times, want 0", writeTool.calls.Load())
	}
	// All 3 assistant+error pairs should have been persisted before stopping.
	if len(persisted) != 6 {
		t.Fatalf("persisted messages = %d, want 6", len(persisted))
	}
}

func TestInvalidToolArgsLoopGuardResetsAfterValidTurn(t *testing.T) {
	bad := func(id string) core.ToolCall {
		return makeInvalidToolCall(id, "write_file", `{"broken`, false, "")
	}
	good := func(id string) core.ToolCall {
		return core.ToolCall{ID: id, Name: "write_file", Arguments: json.RawMessage(`{"path":"ok.txt","content":"ok"}`)}
	}
	p := mockprovider.NewMockProvider("test").
		AddTurn(mockprovider.MockTurn{ToolCalls: []core.ToolCall{bad("b1")}}).
		AddTurn(mockprovider.MockTurn{ToolCalls: []core.ToolCall{bad("b2")}}).
		AddTurn(mockprovider.MockTurn{ToolCalls: []core.ToolCall{good("g1")}}).
		AddTurn(mockprovider.MockTurn{ToolCalls: []core.ToolCall{bad("b3")}}).
		AddTurn(mockprovider.MockTurn{ToolCalls: []core.ToolCall{bad("b4")}}).
		AddTurn(mockprovider.MockTurn{ToolCalls: []core.ToolCall{good("g2")}}).
		AddTextResponse("All good.")

	e := NewEngine(p, nil)
	writeTool := &recordingWriteTool{}
	if err := e.RegisterTool(writeTool); err != nil {
		t.Fatal(err)
	}
	st, err := e.Stream(t.Context(), core.Request{
		Messages: []core.Message{core.UserText("go")},
		Tools:    []core.ToolSpec{writeTool.Spec()},
		MaxTurns: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var events []core.Event
	drainLifecycleEvents(t, st, &events)
	if visibleLifecycleText(events) != "All good." || writeTool.calls.Load() != 2 {
		t.Fatalf("text=%q calls=%d", visibleLifecycleText(events), writeTool.calls.Load())
	}
}

func TestInvalidToolArgsDefenseInDepthRawBytes(t *testing.T) {
	// Simulates a provider emitting raw invalid bytes directly in ToolCall.Arguments
	// without setting InvalidArguments.
	p := mockprovider.NewMockProvider("test").
		AddTurn(mockprovider.MockTurn{ToolCalls: []core.ToolCall{{
			ID:        "raw_bad",
			Name:      "write_file",
			Arguments: json.RawMessage(`{"path":"a.txt","content":"broken`),
		}}}).
		AddTextResponse("Fixed.")

	e := NewEngine(p, nil)
	writeTool := &recordingWriteTool{}
	if err := e.RegisterTool(writeTool); err != nil {
		t.Fatal(err)
	}
	var snapshotErr error
	e.SetAssistantSnapshotCallback(func(_ context.Context, _ int, msg core.Message) error {
		if _, err := json.Marshal(msg.Parts); err != nil {
			snapshotErr = err
		}
		return nil
	})
	st, err := e.Stream(t.Context(), core.Request{
		Messages: []core.Message{core.UserText("go")},
		Tools:    []core.ToolSpec{writeTool.Spec()},
		MaxTurns: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var events []core.Event
	drainLifecycleEvents(t, st, &events)

	if snapshotErr != nil {
		t.Fatalf("snapshot json.Marshal failed: %v", snapshotErr)
	}
	if writeTool.calls.Load() != 0 {
		t.Fatalf("write_file should not have executed on raw invalid JSON")
	}
	if visibleLifecycleText(events) != "Fixed." {
		t.Fatalf("final text = %q", visibleLifecycleText(events))
	}
}

type responsesTestProvider struct {
	client *responses.ResponsesClient
}

func (p *responsesTestProvider) Name() string       { return "responses-test" }
func (p *responsesTestProvider) Credential() string { return "test" }
func (p *responsesTestProvider) Capabilities() core.Capabilities {
	return core.Capabilities{ToolCalls: true}
}
func (p *responsesTestProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	return p.client.Stream(ctx, responses.ResponsesRequest{
		Model:  "gpt-test",
		Input:  responses.BuildResponsesInput(req.Messages),
		Stream: true,
	}, false)
}

func TestInvalidToolArgsResponsesEndToEnd(t *testing.T) {
	var turn atomic.Int32
	var secondRequestBody []byte

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n := turn.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		switch n {
		case 1:
			// Truncated tool call on response.incomplete (max_output_tokens) without output_item.done.
			_, _ = io.WriteString(w, strings.Join([]string{
				"event: response.output_item.added",
				`data: {"output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_trunc","name":"write_file"}}`,
				"",
				"event: response.function_call_arguments.delta",
				`data: {"output_index":0,"delta":"{\"path\":\"site.html\",\"content\":\"<html>truncated-tail"}`,
				"",
				"event: response.incomplete",
				`data: {"response":{"id":"resp_1","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":50,"output_tokens":8192,"total_tokens":8242}}}`,
				"",
			}, "\n"))
		case 2:
			secondRequestBody = append([]byte(nil), body...)
			// Model retries with smaller valid JSON arguments.
			_, _ = io.WriteString(w, strings.Join([]string{
				"event: response.output_item.added",
				`data: {"output_index":0,"item":{"type":"function_call","id":"fc_2","call_id":"call_ok","name":"write_file"}}`,
				"",
				"event: response.output_item.done",
				`data: {"output_index":0,"item":{"type":"function_call","id":"fc_2","call_id":"call_ok","name":"write_file","arguments":"{\"path\":\"site.html\",\"content\":\"<h1>Part 1</h1>\"}","status":"completed"}}`,
				"",
				"event: response.completed",
				`data: {"response":{"id":"resp_2","usage":{"input_tokens":120,"output_tokens":30,"total_tokens":150}}}`,
				"",
			}, "\n"))
		default:
			_, _ = io.WriteString(w, strings.Join([]string{
				"event: response.output_text.delta",
				`data: {"output_index":0,"item_id":"msg_1","delta":"Saved site.html."}`,
				"",
				"event: response.completed",
				`data: {"response":{"id":"resp_3","usage":{"input_tokens":150,"output_tokens":10,"total_tokens":160}}}`,
				"",
			}, "\n"))
		}
	}))
	defer server.Close()

	client := &responses.ResponsesClient{
		BaseURL:            server.URL,
		GetAuthHeader:      func() string { return "Bearer test" },
		DisableServerState: true,
	}
	e := NewEngine(&responsesTestProvider{client: client}, nil)
	writeTool := &recordingWriteTool{}
	if err := e.RegisterTool(writeTool); err != nil {
		t.Fatal(err)
	}

	var totalOutputTokens int
	st, err := e.Stream(t.Context(), core.Request{
		Messages: []core.Message{core.UserText("create site.html")},
		Tools:    []core.ToolSpec{writeTool.Spec()},
		MaxTurns: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var events []core.Event
	drainLifecycleEvents(t, st, &events)
	for _, ev := range events {
		if ev.Type == core.EventUsage && ev.Use != nil {
			totalOutputTokens += ev.Use.OutputTokens
		}
	}

	if writeTool.calls.Load() != 1 || writeTool.last != "site.html:<h1>Part 1</h1>" {
		t.Fatalf("writeTool calls=%d last=%q", writeTool.calls.Load(), writeTool.last)
	}
	if visibleLifecycleText(events) != "Saved site.html." {
		t.Fatalf("final text = %q", visibleLifecycleText(events))
	}
	// Usage from the truncated first turn (8192) must be recorded too.
	if totalOutputTokens != 8192+30+10 {
		t.Fatalf("totalOutputTokens = %d, want %d", totalOutputTokens, 8192+30+10)
	}

	// Verify the second request replayed valid JSON function_call + corrective function_call_output.
	if !json.Valid(secondRequestBody) {
		t.Fatalf("second request body is not valid JSON: %s", secondRequestBody)
	}
	var reqPayload struct {
		Input []struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			Arguments string `json:"arguments"`
			Output    string `json:"output"`
		} `json:"input"`
	}
	if err := json.Unmarshal(secondRequestBody, &reqPayload); err != nil {
		t.Fatalf("unmarshal second request: %v", err)
	}
	var sawSanitizedCall, sawCorrectiveOutput bool
	for _, item := range reqPayload.Input {
		if item.Type == "function_call" && item.CallID == "call_trunc" {
			if item.Arguments != "{}" {
				t.Fatalf("replayed function_call arguments = %q, want {}", item.Arguments)
			}
			sawSanitizedCall = true
		}
		if item.Type == "function_call_output" && item.CallID == "call_trunc" {
			if !strings.Contains(item.Output, "max_output_tokens") || !strings.Contains(item.Output, "NOT executed") || !strings.Contains(item.Output, "truncated-tail") {
				t.Fatalf("unexpected function_call_output: %s", item.Output)
			}
			sawCorrectiveOutput = true
		}
	}
	if !sawSanitizedCall || !sawCorrectiveOutput {
		t.Fatalf("missing replayed pair in second request: call=%v output=%v input=%+v", sawSanitizedCall, sawCorrectiveOutput, reqPayload.Input)
	}
}
