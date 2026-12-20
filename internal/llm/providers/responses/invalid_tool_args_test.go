package responses

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core/stream"
)

func TestResponsesToolState_InvalidJSONProducesRecoverableCall(t *testing.T) {
	state := newResponsesToolState()
	state.StartCall(0, "call_1", "", "write_file")
	raw := `{"path":"page.html","content":"` + strings.Repeat("a", 5000) + `<div>broken`
	state.AppendArguments(0, raw)
	state.FinishCall(0, "call_1", "", "write_file", "")

	if err := state.Validate(); err != nil {
		t.Fatalf("Validate() returned unexpected error for invalid JSON: %v", err)
	}
	calls := state.Calls()
	if len(calls) != 1 {
		t.Fatalf("len(Calls()) = %d, want 1", len(calls))
	}
	call := calls[0]
	if string(call.Arguments) != "{}" || !json.Valid(call.Arguments) {
		t.Fatalf("call.Arguments = %q, want valid {}", call.Arguments)
	}
	if call.InvalidArguments == nil {
		t.Fatal("expected InvalidArguments to be populated")
	}
	if call.InvalidArguments.RawBytes != len(raw) {
		t.Fatalf("RawBytes = %d, want %d", call.InvalidArguments.RawBytes, len(raw))
	}
	if !strings.Contains(call.InvalidArguments.TailSnippet, "<div>broken") {
		t.Fatalf("TailSnippet = %q, want tail near failure", call.InvalidArguments.TailSnippet)
	}
}

func TestResponsesToolState_ValidateStillRejectsUnfinishedAndMissingCallID(t *testing.T) {
	t.Run("unfinished call", func(t *testing.T) {
		state := newResponsesToolState()
		state.StartCall(0, "call_1", "", "write_file")
		if err := state.Validate(); err == nil || !strings.Contains(err.Error(), "ended before tool call 0 completed") {
			t.Fatalf("Validate() = %v, want unfinished tool call error", err)
		}
	})

	t.Run("missing call_id", func(t *testing.T) {
		state := newResponsesToolState()
		state.FinishCall(0, "", "", "write_file", `{}`)
		if err := state.Validate(); err == nil || !strings.Contains(err.Error(), "missing call_id") {
			t.Fatalf("Validate() = %v, want missing call_id error", err)
		}
	})
}

func TestResponsesStream_InvalidToolArgumentsRecoversSanitizesReplayAndEmitsUsage(t *testing.T) {
	brokenArgs := `{"path":"big.html","content":"` + strings.Repeat("<p>hi</p>", 1000) + `unterminated`
	doneItemJSON, err := json.Marshal(map[string]any{
		"type":      "function_call",
		"id":        "fc_1",
		"call_id":   "call_broken",
		"name":      "write_file",
		"arguments": brokenArgs,
		"status":    "completed",
	})
	if err != nil {
		t.Fatal(err)
	}

	sse := strings.Join([]string{
		"event: response.output_item.added",
		`data: {"output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_broken","name":"write_file"}}`,
		"",
		"event: response.output_item.done",
		`data: {"output_index":0,"item":` + string(doneItemJSON) + `}`,
		"",
		"event: response.completed",
		`data: {"response":{"id":"resp_1","usage":{"input_tokens":100,"output_tokens":400,"total_tokens":500}}}`,
		"",
	}, "\n")

	client := &ResponsesClient{
		BaseURL:       "https://example.test/v1/responses",
		GetAuthHeader: func() string { return "Bearer test-token" },
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		})},
	}

	st, err := client.Stream(context.Background(), ResponsesRequest{
		Model:  "gpt-5.2",
		Input:  []ResponsesInputItem{{Type: "message", Role: "user", Content: "build html"}},
		Stream: true,
	}, false)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer st.Close()

	var (
		gotCall   *ToolCall
		gotReplay *ProviderReplayItem
		gotUsage  *Usage
		sawDone   bool
	)
	for {
		ev, recvErr := st.Recv()
		if recvErr == io.EOF {
			break
		}
		if recvErr != nil {
			t.Fatalf("Recv: %v", recvErr)
		}
		switch ev.Type {
		case EventError:
			t.Fatalf("unexpected EventError: %v", ev.Err)
		case EventToolCall:
			gotCall = ev.Tool
		case EventProviderReplay:
			gotReplay = ev.ProviderReplay
		case EventUsage:
			gotUsage = ev.Use
		case EventDone:
			sawDone = true
		}
	}

	if !sawDone {
		t.Fatal("expected EventDone")
	}
	if gotUsage == nil || gotUsage.OutputTokens != 400 {
		t.Fatalf("usage = %+v, want OutputTokens=400", gotUsage)
	}
	if gotCall == nil || gotCall.ID != "call_broken" || gotCall.Name != "write_file" {
		t.Fatalf("gotCall = %+v", gotCall)
	}
	if string(gotCall.Arguments) != "{}" || !json.Valid(gotCall.Arguments) {
		t.Fatalf("gotCall.Arguments = %q, want valid {}", gotCall.Arguments)
	}
	if gotCall.InvalidArguments == nil || gotCall.InvalidArguments.RawBytes != len(brokenArgs) {
		t.Fatalf("InvalidArguments = %+v", gotCall.InvalidArguments)
	}
	if gotReplay == nil {
		t.Fatal("expected sanitized EventProviderReplay")
	}
	var replayed struct {
		Type      string `json:"type"`
		CallID    string `json:"call_id"`
		Arguments string `json:"arguments"`
	}
	if err := json.Unmarshal(gotReplay.Raw, &replayed); err != nil {
		t.Fatalf("unmarshal replay raw: %v", err)
	}
	if replayed.Type != "function_call" || replayed.CallID != "call_broken" || replayed.Arguments != "{}" {
		t.Fatalf("replayed item = %+v, want sanitized arguments={}", replayed)
	}
}

func TestResponsesStream_ValidateErrorStillEmitsUsage(t *testing.T) {
	handler := newResponsesStreamEventHandler(&ResponsesClient{}, 0, false, "test", false, "", false)
	events := make(chan Event, 4)
	send := stream.NewSender(context.Background(), events)

	if _, err := handler.HandleJSONEvent([]byte(`{
		"type":"response.output_item.added",
		"output_index":0,
		"item":{"type":"function_call","call_id":"call_unfin","name":"write_file"}
	}`), "response.output_item.added", send); err != nil {
		t.Fatal(err)
	}
	if _, err := handler.HandleJSONEvent([]byte(`{
		"type":"response.completed",
		"response":{"id":"resp_1","usage":{"input_tokens":50,"output_tokens":75,"total_tokens":125}}
	}`), "response.completed", send); err != nil {
		t.Fatal(err)
	}

	err := handler.Finish(send)
	if err == nil || !strings.Contains(err.Error(), "ended before tool call 0 completed") {
		t.Fatalf("Finish() = %v, want unfinished tool call error", err)
	}
	select {
	case ev := <-events:
		if ev.Type != EventUsage || ev.Use == nil || ev.Use.OutputTokens != 75 {
			t.Fatalf("event = %+v, want usage with OutputTokens=75", ev)
		}
	default:
		t.Fatal("expected EventUsage to be emitted before validation error")
	}
}

func TestResponsesStream_IncompleteMaxOutputTokensTruncatedToolCallRecovers(t *testing.T) {
	for _, tc := range []struct {
		name            string
		includeItemDone bool
	}{
		{name: "without output_item.done", includeItemDone: false},
		{name: "with incomplete output_item.done", includeItemDone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &ResponsesClient{
				LastResponseID:         "resp_prev",
				responseStateSessionID: "sess_1",
			}
			handler := newResponsesStreamEventHandler(client, 0, false, "test", true, "sess_1", false)
			events := make(chan Event, 8)
			send := stream.NewSender(context.Background(), events)

			if _, err := handler.HandleJSONEvent([]byte(`{
				"type":"response.output_item.added",
				"output_index":0,
				"item":{"type":"function_call","id":"fc_1","call_id":"call_trunc","name":"write_file"}
			}`), "response.output_item.added", send); err != nil {
				t.Fatal(err)
			}
			if _, err := handler.HandleJSONEvent([]byte(`{
				"type":"response.function_call_arguments.delta",
				"output_index":0,
				"delta":"{\"path\":\"out.html\",\"content\":\"<html>cut off here"
			}`), "response.function_call_arguments.delta", send); err != nil {
				t.Fatal(err)
			}
			if tc.includeItemDone {
				if _, err := handler.HandleJSONEvent([]byte(`{
					"type":"response.output_item.done",
					"output_index":0,
					"item":{"type":"function_call","id":"fc_1","call_id":"call_trunc","name":"write_file","status":"incomplete","arguments":"{\"path\":\"out.html\",\"content\":\"<html>cut off here"}
				}`), "response.output_item.done", send); err != nil {
					t.Fatal(err)
				}
			}

			completed, err := handler.HandleJSONEvent([]byte(`{
				"type":"response.incomplete",
				"response":{
					"id":"resp_inc",
					"incomplete_details":{"reason":"max_output_tokens"},
					"usage":{"input_tokens":100,"output_tokens":16384,"total_tokens":16484}
				}
			}`), "response.incomplete", send)
			if err != nil || !completed {
				t.Fatalf("HandleJSONEvent(response.incomplete) = (%v, %v), want (true, nil)", completed, err)
			}
			if err := handler.Finish(send); err != nil {
				t.Fatalf("Finish() = %v", err)
			}
			if client.LastResponseID != "" {
				t.Fatalf("LastResponseID = %q, want cleared after recovered incomplete turn", client.LastResponseID)
			}
			close(events)

			var (
				gotCall   *ToolCall
				gotUsage  *Usage
				gotDone   *Event
				gotReplay int
			)
			for ev := range events {
				switch ev.Type {
				case EventToolCall:
					gotCall = ev.Tool
				case EventUsage:
					gotUsage = ev.Use
				case EventDone:
					e := ev
					gotDone = &e
				case EventProviderReplay:
					gotReplay++
				}
			}
			if gotReplay != 0 {
				t.Fatalf("expected 0 replay items on recovered incomplete turn, got %d", gotReplay)
			}
			if gotUsage == nil || gotUsage.OutputTokens != 16384 {
				t.Fatalf("usage = %+v, want OutputTokens=16384", gotUsage)
			}
			if gotDone == nil || gotDone.TerminationReason != "incomplete" {
				t.Fatalf("done = %+v, want TerminationReason=incomplete", gotDone)
			}
			if gotCall == nil || gotCall.ID != "call_trunc" || gotCall.Name != "write_file" {
				t.Fatalf("gotCall = %+v", gotCall)
			}
			if string(gotCall.Arguments) != "{}" || !json.Valid(gotCall.Arguments) {
				t.Fatalf("gotCall.Arguments = %q, want valid {}", gotCall.Arguments)
			}
			if gotCall.InvalidArguments == nil || !gotCall.InvalidArguments.Truncated || gotCall.InvalidArguments.IncompleteReason != "max_output_tokens" {
				t.Fatalf("InvalidArguments = %+v, want truncated max_output_tokens", gotCall.InvalidArguments)
			}
		})
	}
}

func TestResponsesStream_IncompleteNonRecoverablePreservesRealReasonAndUsage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		callID string
		reason string
	}{
		{name: "content_filter with unfinished tool call", callID: "call_1", reason: "content_filter"},
		{name: "max_output_tokens missing call_id", callID: "", reason: "max_output_tokens"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := newResponsesStreamEventHandler(&ResponsesClient{}, 0, false, "test", false, "", false)
			events := make(chan Event, 4)
			send := stream.NewSender(context.Background(), events)

			if _, err := handler.HandleJSONEvent([]byte(`{
				"type":"response.output_item.added",
				"output_index":0,
				"item":{"type":"function_call","call_id":"`+tc.callID+`","name":"write_file"}
			}`), "response.output_item.added", send); err != nil {
				t.Fatal(err)
			}
			completed, err := handler.HandleJSONEvent([]byte(`{
				"type":"response.incomplete",
				"response":{
					"id":"resp_inc",
					"incomplete_details":{"reason":"`+tc.reason+`"},
					"usage":{"input_tokens":20,"output_tokens":30,"total_tokens":50}
				}
			}`), "response.incomplete", send)
			if completed {
				t.Fatal("expected completed=false")
			}
			var incompleteErr *ResponsesIncompleteError
			if !errors.As(err, &incompleteErr) || incompleteErr.Reason != tc.reason {
				t.Fatalf("err = %T (%v), want ResponsesIncompleteError{%q}", err, err, tc.reason)
			}
			select {
			case ev := <-events:
				if ev.Type != EventUsage || ev.Use == nil || ev.Use.OutputTokens != 30 {
					t.Fatalf("event = %+v, want usage OutputTokens=30", ev)
				}
			default:
				t.Fatal("expected usage to be emitted before ResponsesIncompleteError")
			}
		})
	}
}

func TestBuildResponsesInput_SanitizesInvalidFunctionCallReplayAndArgs(t *testing.T) {
	messages := []Message{
		{
			Role: RoleAssistant,
			Parts: []Part{
				{
					Type: PartProviderReplay,
					ProviderReplay: &ProviderReplayItem{
						Raw: json.RawMessage(`{"type":"function_call","call_id":"call_1","name":"write_file","arguments":"{\"content\":\"broken"}`),
					},
				},
				{
					Type: PartToolCall,
					ToolCall: &ToolCall{
						ID:        "call_1",
						Name:      "write_file",
						Arguments: json.RawMessage(`{}`),
					},
				},
			},
		},
		{
			Role: RoleTool,
			Parts: []Part{{
				Type: PartToolResult,
				ToolResult: &ToolResult{
					ID:      "call_1",
					Name:    "write_file",
					Content: "Error: invalid JSON arguments",
					IsError: true,
				},
			}},
		},
	}

	items := BuildResponsesInput(messages)
	if len(items) != 2 {
		t.Fatalf("len(items) = %d, want 2", len(items))
	}
	wire, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("json.Marshal(items): %v", err)
	}
	var decoded []struct {
		Type      string `json:"type"`
		Arguments string `json:"arguments"`
	}
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatalf("unmarshal wire: %v", err)
	}
	if decoded[0].Type != "function_call" || decoded[0].Arguments != "{}" {
		t.Fatalf("replayed function_call = %+v, want sanitized arguments={}", decoded[0])
	}

	// Also verify fallback path without PartProviderReplay sanitizes broken ToolCall.Arguments.
	noReplay := []Message{
		{
			Role: RoleAssistant,
			Parts: []Part{{
				Type: PartToolCall,
				ToolCall: &ToolCall{
					ID:        "call_2",
					Name:      "write_file",
					Arguments: json.RawMessage(`{"broken`),
				},
			}},
		},
		{
			Role: RoleTool,
			Parts: []Part{{
				Type:       PartToolResult,
				ToolResult: &ToolResult{ID: "call_2", Name: "write_file", Content: "err", IsError: true},
			}},
		},
	}
	fallbackItems := BuildResponsesInput(noReplay)
	if len(fallbackItems) != 2 || fallbackItems[0].Arguments != "{}" {
		t.Fatalf("fallbackItems = %+v, want sanitized arguments={}", fallbackItems)
	}
}
