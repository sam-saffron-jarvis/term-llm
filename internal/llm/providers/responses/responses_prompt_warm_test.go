package responses

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// The warming request shares nothing with the WebSocket conversation, which
// carries on from its own last response.
func TestPromptWarmLeavesTheWebSocketConversationAlone(t *testing.T) {
	completed := func(id string) map[string]any {
		return map[string]any{"type": "response.completed", "response": map[string]any{"id": id, "usage": map[string]any{"input_tokens": 5000, "output_tokens": 3}}}
	}
	handshakes := 0
	socket := make(chan map[string]any, 2)
	var posted map[string]any
	var postedHeader http.Header
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			postedHeader = r.Header.Clone()
			_ = json.NewDecoder(r.Body).Decode(&posted)
			body, _ := json.Marshal(completed("resp_warm"))
			_, _ = w.Write([]byte("data: " + string(body) + "\n\n"))
			return
		}
		handshakes++
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		for _, id := range []string{"resp_1", "resp_2"} {
			var request map[string]any
			if conn.ReadJSON(&request) != nil {
				return
			}
			socket <- request
			_ = conn.WriteJSON(map[string]any{"type": "response.output_item.done", "output_index": 0, "item": map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "old"}}}})
			_ = conn.WriteJSON(completed(id))
		}
	}))
	defer server.Close()

	client := &ResponsesClient{
		BaseURL: server.URL, UseWebSocket: true, WebSocketServerState: true, DisableServerState: true,
		GetAuthHeader: func() string { return "Bearer test" },
		PromptWarm:    func(string) PromptWarmPolicy { return PromptWarmPolicy{Interval: time.Minute} },
	}
	var warm *core.PromptWarm
	ctx := core.WithPromptWarmCapture(t.Context(), func(w core.PromptWarm) { warm = &w })
	send := func(messages ...Message) map[string]any {
		t.Helper()
		stream, err := client.Stream(ctx, ResponsesRequest{Model: "gpt-test", SessionID: "chat", Messages: messages, Stream: true}, false)
		must.NoErr(t, err)
		defer stream.Close()
		for {
			if _, err := stream.Recv(); err == io.EOF {
				return <-socket
			} else if err != nil {
				t.Fatal(err)
			}
		}
	}

	send(UserText("one"))
	if warm == nil {
		t.Fatal("nothing to warm after a completed response")
	}
	must.NoErr(t, must.ErrOf(warm.Send(t.Context())))
	if posted["type"] != nil || posted["max_output_tokens"] != 16.0 || posted["store"] != false || postedHeader.Get("session_id") != "chat" || postedHeader.Get("Authorization") != "Bearer test" {
		t.Errorf("warming request = %v with headers %v", posted, postedHeader)
	}
	if _, set := posted["tool_choice"]; set {
		t.Error("tool_choice sent without any tools")
	}
	second := send(UserText("one"), AssistantText("old"), UserText("two"))
	if handshakes != 1 || second["previous_response_id"] != "resp_1" || strings.Contains(toJSON(second["input"]), "one") {
		t.Errorf("after %d handshakes the next request was %v", handshakes, second)
	}
}

type doneStream struct{ events []Event }

func (s *doneStream) Close() error { return nil }
func (s *doneStream) Recv() (Event, error) {
	if len(s.events) == 0 {
		return Event{}, io.EOF
	}
	event := s.events[0]
	s.events = s.events[1:]
	return event, nil
}

// ChatGPT reports no writes, and no reads for a new prompt that is nevertheless
// cached. Assuming a worthless cache would then stop the keepalive at once.
func TestExpectedRepeat(t *testing.T) {
	for name, tc := range map[string]struct {
		used    Usage
		prewarm bool
		want    Usage
	}{
		"nothing reported":          {Usage{InputTokens: 9772, OutputTokens: 300}, false, Usage{CachedInputTokens: 9772, OutputTokens: 16}},
		"reads only":                {Usage{InputTokens: 100, CachedInputTokens: 5000}, false, Usage{CachedInputTokens: 5100, OutputTokens: 16}},
		"writes reported":           {Usage{InputTokens: 100, CachedInputTokens: 5000, CacheWriteTokens: 900}, false, Usage{InputTokens: 100, CachedInputTokens: 5900, OutputTokens: 16}},
		"prewarm generates nothing": {Usage{InputTokens: 100, CacheWriteTokens: 5000}, true, Usage{InputTokens: 100, CachedInputTokens: 5000}},
	} {
		if got := expectedRepeat(tc.used, tc.prewarm); got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}

func TestPromptWarmIsOfferedOnlyForPlainCompletedRequests(t *testing.T) {
	done := []Event{{Type: EventUsage, Use: &Usage{InputTokens: 100, CachedInputTokens: 5000}}, {Type: EventDone}}
	for name, tc := range map[string]struct {
		req    ResponsesRequest
		events []Event
		media  bool
		clone  bool
		want   bool
	}{
		"plain":           {events: done, want: true},
		"small prompt":    {events: []Event{{Type: EventUsage, Use: &Usage{InputTokens: 2000}}, {Type: EventDone}}},
		"unknown size":    {events: []Event{{Type: EventDone}}},
		"never completed": {events: done[:1]},
		"websocket only":  {events: done, req: ResponsesRequest{ForceWebSocket: true}},
		"multi-agent":     {events: done, req: ResponsesRequest{MultiAgent: &ResponsesMultiAgent{Enabled: true}}},
		"audio":           {events: done, media: true},
		"helper clone":    {events: done, clone: true},
	} {
		t.Run(name, func(t *testing.T) {
			client := &ResponsesClient{PromptWarm: func(string) PromptWarmPolicy { return PromptWarmPolicy{Interval: time.Minute} }}
			if tc.clone {
				client = cloneResponsesClientFreshConversation(client)
			}
			captured := false
			ctx := core.WithPromptWarmCapture(context.Background(), func(core.PromptWarm) { captured = true })
			var stream Stream = &doneStream{tc.events}
			client.offerPromptWarm(ctx, &stream, tc.req, tc.media, time.Now())
			for {
				if _, err := stream.Recv(); err != nil {
					break
				}
			}
			if captured != tc.want {
				t.Errorf("offered = %v, want %v", captured, tc.want)
			}
		})
	}
}
