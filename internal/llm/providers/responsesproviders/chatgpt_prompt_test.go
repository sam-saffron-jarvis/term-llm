package responsesproviders

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func chatGPTWireMessage(role, text string) map[string]any {
	return map[string]any{"type": "message", "role": role, "content": text}
}

func assertChatGPTWireInput(t *testing.T, payload map[string]any, want ...any) {
	t.Helper()
	if instructions, ok := payload["instructions"]; ok {
		t.Errorf("unexpected top-level instructions: %v", instructions)
	}
	if got := payload["input"]; !reflect.DeepEqual(got, want) {
		t.Errorf("input = %#v, want %#v", got, want)
	}
}

func TestChatGPTHTTPSystemPromptInInput(t *testing.T) {
	for _, tt := range []struct {
		name     string
		messages []Message
		want     []any
	}{
		{
			name:     "leading system prompt",
			messages: []Message{SystemText("Base prompt"), UserText("Hello")},
			want:     []any{chatGPTWireMessage("developer", "Base prompt"), chatGPTWireMessage("user", "Hello")},
		},
		{
			name: "two system prompts and a conversation-start developer message",
			messages: []Message{
				SystemText("Base prompt"),
				SystemText("Use concise answers"),
				{Role: core.RoleDeveloper, Parts: []Part{{Type: PartText, Text: "Conversation start"}}},
				UserText("Hello"),
			},
			want: []any{
				chatGPTWireMessage("developer", "Base prompt"),
				chatGPTWireMessage("developer", "Use concise answers"),
				chatGPTWireMessage("developer", "Conversation start"),
				chatGPTWireMessage("user", "Hello"),
			},
		},
		{
			name: "mid-transcript system update stays in place",
			messages: []Message{
				SystemText("Base prompt"), UserText("Hello"), AssistantText("Hi"),
				SystemText("Updated prompt"), UserText("Next question"),
			},
			want: []any{
				chatGPTWireMessage("developer", "Base prompt"), chatGPTWireMessage("user", "Hello"), chatGPTWireMessage("assistant", "Hi"),
				chatGPTWireMessage("developer", "Updated prompt"), chatGPTWireMessage("user", "Next question"),
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			provider := newChatGPTPromptTestProvider(ChatGPTProviderOptions{})
			provider.responsesClient = NewChatGPTResponsesClient(provider.creds)
			var payload map[string]any
			provider.responsesClient.HTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
					return nil, err
				}
				return sseResponse(`data: {"type":"response.completed","response":{"id":"resp_http"}}`), nil
			})}
			drainChatGPTPromptTestRequest(t, provider, Request{Messages: tt.messages})
			assertChatGPTWireInput(t, payload, tt.want...)
		})
	}
}

func newChatGPTPromptTestProvider(opts ChatGPTProviderOptions) *ChatGPTProvider {
	return NewChatGPTProviderWithCredsAndOptions(&credentials.ChatGPTCredentials{
		AccessToken: "test-token",
		AccountID:   "test-account",
		ExpiresAt:   time.Now().Add(time.Hour).Unix(),
	}, "gpt-6-astra", opts)
}

func drainChatGPTPromptTestRequest(t *testing.T, provider *ChatGPTProvider, req Request) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stream, err := provider.Stream(ctx, req)
	must.NoErr(t, err)
	defer stream.Close()
	drainStreamToDone(t, stream)
}

func newChatGPTPromptTestWebSocket(t *testing.T, replies ...[]string) (*ChatGPTProvider, <-chan map[string]any) {
	t.Helper()
	requests := make(chan map[string]any, len(replies))
	var handshakes atomic.Int32
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handshakes.Add(1) != 1 {
			t.Error("expected all requests on the original WebSocket")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for i, events := range replies {
			var payload map[string]any
			if err := conn.ReadJSON(&payload); err != nil {
				t.Errorf("read request %d: %v", i+1, err)
				return
			}
			requests <- payload
			for _, event := range events {
				if err := conn.WriteMessage(websocket.TextMessage, []byte(event)); err != nil {
					t.Errorf("write response event: %v", err)
					return
				}
			}
			completed := fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%d"}}`, i+1)
			if err := conn.WriteMessage(websocket.TextMessage, []byte(completed)); err != nil {
				t.Errorf("write completion: %v", err)
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	provider := newChatGPTPromptTestProvider(ChatGPTProviderOptions{BaseURL: server.URL, UseWebSocket: true})
	t.Cleanup(provider.ResetConversation)
	return provider, requests
}

func receiveChatGPTPromptTestRequest(t *testing.T, requests <-chan map[string]any) map[string]any {
	t.Helper()
	select {
	case payload := <-requests:
		return payload
	default:
		t.Fatal("no WebSocket request captured")
		return nil
	}
}

func TestChatGPTWebSocketSystemPromptContinuation(t *testing.T) {
	for _, tt := range []struct {
		name           string
		secondPrompt   string
		wantPreviousID string
		wantInput      []any
	}{
		{
			name:           "unchanged prompt sends only the suffix",
			secondPrompt:   "Base prompt",
			wantPreviousID: "resp_1",
			wantInput:      []any{chatGPTWireMessage("user", "Second question")},
		},
		{
			name:         "changed prompt sends the full transcript",
			secondPrompt: "Updated prompt",
			wantInput: []any{
				chatGPTWireMessage("developer", "Updated prompt"), chatGPTWireMessage("user", "First question"),
				chatGPTWireMessage("assistant", "First answer"), chatGPTWireMessage("user", "Second question"),
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			provider, requests := newChatGPTPromptTestWebSocket(t, []string{
				`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"First answer"}]}}`,
			}, nil)
			drainChatGPTPromptTestRequest(t, provider, Request{
				SessionID: "prompt-continuation",
				Messages:  []Message{SystemText("Base prompt"), UserText("First question")},
			})
			first := receiveChatGPTPromptTestRequest(t, requests)
			assertChatGPTWireInput(t, first, chatGPTWireMessage("developer", "Base prompt"), chatGPTWireMessage("user", "First question"))

			drainChatGPTPromptTestRequest(t, provider, Request{
				SessionID: "prompt-continuation",
				Messages:  []Message{SystemText(tt.secondPrompt), UserText("First question"), AssistantText("First answer"), UserText("Second question")},
			})
			second := receiveChatGPTPromptTestRequest(t, requests)
			if got, ok := second["previous_response_id"]; ok != (tt.wantPreviousID != "") || (ok && got != tt.wantPreviousID) {
				t.Errorf("second previous_response_id = %v (present=%t), want %q (empty means absent)", got, ok, tt.wantPreviousID)
			}
			assertChatGPTWireInput(t, second, tt.wantInput...)
		})
	}
}

// The engine stores each response's exact output items as provider replay
// parts and the next request replays them verbatim. The continuation baseline
// must accept that form; otherwise every turn, including tool-loop steps,
// resends the whole transcript without previous_response_id.
func TestChatGPTWebSocketContinuationAcceptsProviderReplay(t *testing.T) {
	reasoning := `{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"opaque"}`
	answer := `{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"First answer","annotations":[],"logprobs":[]}],"phase":"final_answer"}`
	call := `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"search","arguments":"{\"path\":null,\"pattern\":\"*.txt\"}","status":"completed"}`
	done := func(index int, item string) string {
		return fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, index, item)
	}
	replay := func(items ...string) []Part {
		parts := make([]Part, len(items))
		for i, item := range items {
			parts[i] = Part{Type: PartProviderReplay, ProviderReplay: &ProviderReplayItem{Raw: json.RawMessage(item)}}
		}
		return parts
	}
	tools := []ToolSpec{{Name: "search", Description: "Search files", Schema: map[string]any{
		"type":       "object",
		"properties": map[string]any{"path": map[string]any{"type": "string"}, "pattern": map[string]any{"type": "string"}},
		"required":   []any{"pattern"},
	}}}
	provider, requests := newChatGPTPromptTestWebSocket(t,
		[]string{done(0, reasoning), done(1, answer)},
		[]string{done(0, call)},
		[]string{done(0, `{"type":"message","id":"msg_3","role":"assistant","status":"completed","content":[{"type":"output_text","text":"One match"}]}`)},
	)
	callPart := Part{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "call_1", Name: "search", Arguments: json.RawMessage(`{"pattern":"*.txt"}`)}}
	transcripts := [][]Message{
		{SystemText("Base prompt"), UserText("First question")},
		{UserText("Second question")},
		{{Role: core.RoleAssistant, Parts: append(replay(call), callPart)}, core.ToolResultMessage("call_1", "search", "notes.txt", nil)},
	}
	// One context spans the run: a socket retained for a tool continuation
	// closes when the run's context ends.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var messages []Message
	for i, turn := range transcripts {
		messages = append(messages, turn...)
		stream, err := provider.Stream(ctx, Request{SessionID: "replay-continuation", Messages: messages, Tools: tools})
		must.NoErr(t, err)
		drainStreamToDone(t, stream)
		stream.Close()
		payload := receiveChatGPTPromptTestRequest(t, requests)
		if i > 0 {
			if got := payload["previous_response_id"]; got != fmt.Sprintf("resp_%d", i) {
				t.Errorf("request %d previous_response_id = %v, want resp_%d", i+1, got, i)
			}
			if input, _ := payload["input"].([]any); len(input) != 1 {
				t.Errorf("request %d input = %#v, want only the new item", i+1, payload["input"])
			}
		}
		if i == 0 {
			messages = append(messages, Message{Role: core.RoleAssistant, Parts: replay(reasoning, answer)})
		}
	}
}

func TestChatGPTNativeToolDiscoveryWebSocketSystemPromptInInput(t *testing.T) {
	provider, requests := newChatGPTPromptTestWebSocket(t, nil)
	drainChatGPTPromptTestRequest(t, provider, Request{
		Messages: []Message{SystemText("Base prompt"), UserText("Find a tool")},
		NativeToolDiscovery: &core.NativeToolDiscoveryRequest{Search: ToolSpec{
			Description: "Find a tool",
			Schema:      map[string]any{"type": "object"},
		}},
	})
	payload := receiveChatGPTPromptTestRequest(t, requests)
	tools, _ := payload["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %#v, want one native tool_search", payload["tools"])
	}
	if tool, ok := tools[0].(map[string]any); !ok || tool["type"] != "tool_search" || tool["execution"] != "client" {
		t.Errorf("tool = %#v, want client tool_search", tools[0])
	}
	assertChatGPTWireInput(t, payload, chatGPTWireMessage("developer", "Base prompt"), chatGPTWireMessage("user", "Find a tool"))
}
