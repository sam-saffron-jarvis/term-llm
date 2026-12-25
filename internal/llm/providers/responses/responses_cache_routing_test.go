package responses

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestResponsesHTTPSendsCacheRoutingIDAsSessionID(t *testing.T) {
	for _, tc := range []struct {
		name           string
		firstStatus    int
		stateSessionID string
		wantPrevious   []string
	}{
		{"initial", http.StatusOK, "", []string{""}},
		{"retry missing previous response", http.StatusNotFound, "A", []string{"resp_prev", ""}},
		{"auth retry", http.StatusUnauthorized, "A", []string{"resp_prev", "resp_prev"}},
		{"different owner with same routing ID", http.StatusOK, "R", []string{""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type request struct{ routingID, previous string }
			requests := make(chan request, 3)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload ResponsesRequest
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Errorf("decode request: %v", err)
					http.Error(w, "bad request", http.StatusBadRequest)
					return
				}
				first := len(requests) == 0
				requests <- request{r.Header.Get("session_id"), payload.PreviousResponseID}
				if first && tc.firstStatus != http.StatusOK {
					http.Error(w, "retry", tc.firstStatus)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_new\"}}\n\n")
			}))
			defer server.Close()
			client := &ResponsesClient{
				BaseURL: server.URL, HTTPClient: server.Client(),
				GetAuthHeader: func() string { return "Bearer test-token" },
				OnAuthRetry:   func(_ context.Context) error { return nil },
			}
			if tc.stateSessionID != "" {
				client.LastResponseID = "resp_prev"
				client.responseStateSessionID = tc.stateSessionID
			}
			stream, err := client.Stream(t.Context(), ResponsesRequest{
				Model: "gpt-test", SessionID: "A", CacheRoutingID: "R", Stream: true,
				Input: []ResponsesInputItem{{Type: "message", Role: "user", Content: "hello"}},
			}, false)
			must.NoErr(t, err)
			defer stream.Close()
			drainStreamToDone(t, stream)
			if len(requests) != len(tc.wantPrevious) {
				t.Fatalf("HTTP requests = %d, want %d", len(requests), len(tc.wantPrevious))
			}
			for i, previous := range tc.wantPrevious {
				if got := <-requests; got != (request{"R", previous}) {
					t.Errorf("request %d = %+v, want cache routing ID R and previous_response_id %q", i+1, got, previous)
				}
			}
		})
	}
}

func TestResponsesWebSocketCacheRoutingIDDoesNotShareOwnership(t *testing.T) {
	type observed struct {
		connection int32
		routingID  string
		previous   string
		inputCount int
	}
	requests := make(chan observed, 4)
	var connections atomic.Int32
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		id := connections.Add(1)
		for turn := 1; ; turn++ {
			var payload ResponsesRequest
			if err := conn.ReadJSON(&payload); err != nil {
				return
			}
			requests <- observed{id, r.Header.Get("session_id"), payload.PreviousResponseID, len(payload.Input)}
			if err := conn.WriteJSON(map[string]any{"type": "response.completed", "response": map[string]any{"id": fmt.Sprintf("resp_%d_%d", id, turn)}}); err != nil {
				t.Errorf("write response: %v", err)
				return
			}
		}
	}))
	defer server.Close()
	client := &ResponsesClient{BaseURL: server.URL, UseWebSocket: true, WebSocketServerState: true, DisableServerState: true}
	defer client.ResetConversation()
	var input []ResponsesInputItem
	for i, tc := range []struct {
		owner, routingID string
		want             observed
	}{
		{"A", "R", observed{1, "R", "", 1}},
		{"A", "R", observed{1, "R", "resp_1_1", 1}},
		{"A", "S", observed{2, "S", "", 3}},
		{"B", "S", observed{3, "S", "", 4}},
	} {
		// Use an exact grow-only prefix so the second turn can continue, and
		// a broken ownership check would have an otherwise valid prefix.
		input = append(input, ResponsesInputItem{Type: "message", Role: "user", Content: fmt.Sprintf("turn %d", i+1)})
		stream, err := client.Stream(t.Context(), ResponsesRequest{
			Model: "gpt-test", SessionID: tc.owner, CacheRoutingID: tc.routingID,
			ForceWebSocket: true, Input: input, Stream: true,
		}, false)
		must.NoErr(t, err)
		drainStreamToDone(t, stream)
		_ = stream.Close()
		select {
		case got := <-requests:
			if got != tc.want {
				t.Errorf("turn %d (%s/%s) = %+v, want %+v", i+1, tc.owner, tc.routingID, got, tc.want)
			}
		default:
			t.Fatalf("turn %d did not reach the WebSocket server", i+1)
		}
	}
}
