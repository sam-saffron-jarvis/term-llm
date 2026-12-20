package opencompat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCompatToolState_InvalidJSONProducesRecoverableCall(t *testing.T) {
	s := newCompatToolState()
	raw := `{"path":"report.html","content":"` + strings.Repeat("<div>x</div>", 200) + `truncated`
	call := oaiToolCall{Index: intPtr(0), ID: "call_1"}
	call.Function.Name = "write_file"
	call.Function.Arguments = raw
	s.Add([]oaiToolCall{call})

	if err := s.Validate(); err != nil {
		t.Fatalf("Validate() returned unexpected error for invalid JSON: %v", err)
	}
	calls := s.Calls()
	if len(calls) != 1 {
		t.Fatalf("len(Calls()) = %d, want 1", len(calls))
	}
	if string(calls[0].Arguments) != "{}" || !json.Valid(calls[0].Arguments) {
		t.Fatalf("Arguments = %q, want valid {}", calls[0].Arguments)
	}
	if calls[0].InvalidArguments == nil {
		t.Fatal("expected InvalidArguments to be populated")
	}
	if calls[0].InvalidArguments.RawBytes != len(raw) {
		t.Fatalf("RawBytes = %d, want %d", calls[0].InvalidArguments.RawBytes, len(raw))
	}
	if !strings.Contains(calls[0].InvalidArguments.TailSnippet, "truncated") {
		t.Fatalf("TailSnippet = %q, want tail near failure", calls[0].InvalidArguments.TailSnippet)
	}
}

func TestCompatToolState_ValidateStillRejectsMissingIDOrName(t *testing.T) {
	t.Run("missing id", func(t *testing.T) {
		s := newCompatToolState()
		c := oaiToolCall{Index: intPtr(0)}
		c.Function.Name = "write_file"
		s.Add([]oaiToolCall{c})
		if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "missing tool call id") {
			t.Fatalf("Validate() = %v", err)
		}
	})
	t.Run("missing name", func(t *testing.T) {
		s := newCompatToolState()
		c := oaiToolCall{Index: intPtr(0), ID: "call_1"}
		s.Add([]oaiToolCall{c})
		if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "missing tool name") {
			t.Fatalf("Validate() = %v", err)
		}
	})
}

func TestOpenAICompatStream_InvalidToolArgumentsEmitsRecoverableCallAndUsage(t *testing.T) {
	chunk1 := oaiChatResponse{
		Choices: []oaiChoice{{
			Delta: &oaiMessage{ToolCalls: []oaiToolCall{{}}},
		}},
	}
	chunk1.Choices[0].Delta.ToolCalls[0].Index = intPtr(0)
	chunk1.Choices[0].Delta.ToolCalls[0].ID = "call_bad"
	chunk1.Choices[0].Delta.ToolCalls[0].Function.Name = "write_file"
	chunk1.Choices[0].Delta.ToolCalls[0].Function.Arguments = `{"path":"a.html","content":"unterminated`

	chunk2 := oaiChatResponse{
		Choices: []oaiChoice{{
			FinishReason: "tool_calls",
		}},
		Usage: &oaiUsage{PromptTokens: 120, CompletionTokens: 340, TotalTokens: 460},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ch := range []oaiChatResponse{chunk1, chunk2} {
			b, _ := json.Marshal(ch)
			_, _ = w.Write([]byte("data: "))
			_, _ = w.Write(b)
			_, _ = w.Write([]byte("\n\n"))
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	provider := NewOpenAICompatProvider(server.URL, "", "test-model", "Test")
	st, err := provider.Stream(context.Background(), Request{Messages: []Message{UserText("write html")}})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer st.Close()

	var (
		gotCall  *ToolCall
		gotUsage *Usage
		sawDone  bool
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
		case EventUsage:
			gotUsage = ev.Use
		case EventDone:
			sawDone = true
		}
	}
	if !sawDone {
		t.Fatal("expected EventDone")
	}
	if gotUsage == nil || gotUsage.OutputTokens != 340 {
		t.Fatalf("usage = %+v, want OutputTokens=340", gotUsage)
	}
	if gotCall == nil || gotCall.ID != "call_bad" || gotCall.Name != "write_file" {
		t.Fatalf("gotCall = %+v", gotCall)
	}
	if string(gotCall.Arguments) != "{}" || !json.Valid(gotCall.Arguments) {
		t.Fatalf("Arguments = %q, want valid {}", gotCall.Arguments)
	}
	if gotCall.InvalidArguments == nil {
		t.Fatal("expected InvalidArguments to be populated")
	}
}

func TestOpenAICompatStream_OutputLimitStillEmitsUsage(t *testing.T) {
	chunk1 := oaiChatResponse{
		Choices: []oaiChoice{{
			Delta:        &oaiMessage{ToolCalls: []oaiToolCall{{}}},
			FinishReason: "length",
		}},
		Usage: &oaiUsage{PromptTokens: 100, CompletionTokens: 4096, TotalTokens: 4196},
	}
	chunk1.Choices[0].Delta.ToolCalls[0].ID = "call_1"
	chunk1.Choices[0].Delta.ToolCalls[0].Function.Name = "write_file"
	chunk1.Choices[0].Delta.ToolCalls[0].Function.Arguments = `{"content":"cut`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		b, _ := json.Marshal(chunk1)
		_, _ = w.Write([]byte("data: "))
		_, _ = w.Write(b)
		_, _ = w.Write([]byte("\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()

	provider := NewOpenAICompatProvider(server.URL, "", "test-model", "Test")
	st, err := provider.Stream(context.Background(), Request{Messages: []Message{UserText("hi")}})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer st.Close()

	var (
		gotUsage *Usage
		gotErr   error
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
		case EventUsage:
			gotUsage = ev.Use
		case EventError:
			gotErr = ev.Err
		}
	}
	var outErr *OutputLimitError
	if !errors.As(gotErr, &outErr) {
		t.Fatalf("gotErr = %v, want OutputLimitError", gotErr)
	}
	if gotUsage == nil || gotUsage.OutputTokens != 4096 {
		t.Fatalf("usage = %+v, want OutputTokens=4096", gotUsage)
	}
}

func TestBuildCompatMessages_SanitizesInvalidToolCallArgumentsOnReplay(t *testing.T) {
	messages := []Message{
		{
			Role: RoleAssistant,
			Parts: []Part{{
				Type: PartToolCall,
				ToolCall: &ToolCall{
					ID:        "call_1",
					Name:      "write_file",
					Arguments: json.RawMessage(`{"broken`),
				},
			}},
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

	oaiMsgs := buildCompatMessages(messages)
	if len(oaiMsgs) != 2 || len(oaiMsgs[0].ToolCalls) != 1 {
		t.Fatalf("oaiMsgs = %+v", oaiMsgs)
	}
	if got := oaiMsgs[0].ToolCalls[0].Function.Arguments; got != "{}" {
		t.Fatalf("replayed arguments = %q, want {}", got)
	}
	if _, err := json.Marshal(oaiMsgs); err != nil {
		t.Fatalf("json.Marshal(oaiMsgs) failed: %v", err)
	}
}
