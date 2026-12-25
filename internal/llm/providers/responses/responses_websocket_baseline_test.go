package responses

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestResponsesWebSocketContinuationBaselineOutputAlternatives(t *testing.T) {
	request := ResponsesInputItem{Type: "message", Role: "user", Content: "initial"}
	output := ResponsesInputItem{Type: "message", Role: "assistant", Content: "old"}
	other := ResponsesInputItem{Raw: json.RawMessage(testWebSearchCallRaw)}
	next := ResponsesInputItem{Type: "message", Role: "user", Content: "follow-up"}
	for _, tc := range []struct {
		name    string
		outputs [][]ResponsesInputItem
		current []ResponsesInputItem
		want    bool
	}{
		{"empty candidate cannot match omitted output", [][]ResponsesInputItem{{other}, nil}, []ResponsesInputItem{request, next}, false},
		{"exact output still matches", [][]ResponsesInputItem{{other}, nil}, []ResponsesInputItem{request, other, next}, true},
		{"genuinely empty output matches", [][]ResponsesInputItem{nil, nil}, []ResponsesInputItem{request, next}, true},
		{"longest matching output wins", [][]ResponsesInputItem{{output}, {output, other}}, []ResponsesInputItem{request, output, other, next}, true},
		{"shorter matching output is still valid", [][]ResponsesInputItem{{output, other}, {output}}, []ResponsesInputItem{request, output, next}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseline := newResponsesWebSocketContinuationBaseline("session", "response", []ResponsesInputItem{request}, tc.outputs...)
			suffix, ok := baseline.incrementalSuffix("session", "response", tc.current)
			if ok != tc.want || (ok && !reflect.DeepEqual(suffix, []ResponsesInputItem{next})) {
				t.Fatalf("incrementalSuffix = (%#v, %v), want match=%v with only the follow-up on match", suffix, ok, tc.want)
			}
		})
	}
}

func TestResponsesWebSocketFingerprintFailureDoesNotUseDurableSuffix(t *testing.T) {
	initial := ResponsesInputItem{Type: "message", Role: "user", Content: "initial"}
	output := ResponsesInputItem{Type: "message", Role: "assistant", Content: "answer"}
	next := ResponsesInputItem{Type: "message", Role: "user", Content: "follow-up"}
	invalid := ResponsesInputItem{Raw: json.RawMessage(`{"type":`)}
	for _, tc := range []struct {
		name    string
		input   []ResponsesInputItem
		outputs [][]ResponsesInputItem
	}{
		{"input", []ResponsesInputItem{invalid}, [][]ResponsesInputItem{{output}}},
		{"exact output", []ResponsesInputItem{initial}, [][]ResponsesInputItem{{invalid}, {output}}},
		{"normalized output after valid exact output", []ResponsesInputItem{initial}, [][]ResponsesInputItem{{output}, {invalid}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &ResponsesClient{
				LastResponseID:         "first",
				wsLastRequest:          &ResponsesRequest{Model: "gpt-test"},
				wsContinuationBaseline: newResponsesWebSocketContinuationBaseline("", "first", tc.input, tc.outputs...),
			}
			full := []ResponsesInputItem{initial, output, next}
			prepared := client.prepareWebSocketContinuationLocked(ResponsesRequest{Model: "gpt-test"}, func() []ResponsesInputItem {
				t.Error("local fingerprint failure must not try the durable-provider suffix heuristic")
				return []ResponsesInputItem{next}
			}, func() []ResponsesInputItem { return full })
			if client.wsContinuationBaseline == nil || prepared.PreviousResponseID != "" || !reflect.DeepEqual(prepared.Input, full) {
				t.Fatalf("want unproven local baseline and full input; baseline=%#v id=%q input=%s", client.wsContinuationBaseline, prepared.PreviousResponseID, toJSON(prepared.Input))
			}
		})
	}
}

func TestResponsesWebSocketContinuationRequiresRecordedOutput(t *testing.T) {
	type wireRequest struct {
		PreviousResponseID string          `json:"previous_response_id"`
		Input              json.RawMessage `json:"input"`
	}
	const discovery = `{"type":"tool_search_call","execution":"client","call_id":"search-1","status":"completed","arguments":{}}`
	const final = `{"type":"message","role":"assistant","phase":"final_answer","id":"msg","content":[{"type":"output_text","text":"answer"}]}`
	const normalizedFinal = `{"type":"message","role":"assistant","content":"answer"}`
	done := func(items ...string) []string {
		events := make([]string, len(items))
		for i, item := range items {
			events[i] = fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, i, item)
		}
		return events
	}
	mixedSnapshot := `,"output":[` + testWebSearchCallRaw + `,` + final + `]`
	for _, tc := range []struct {
		name, snapshot            string
		itemEvents, replay        []string
		wantContinuation, durable bool
	}{
		{name: "hosted search omitted", itemEvents: done(testWebSearchCallRaw)},
		{name: "hosted search replayed", itemEvents: done(testWebSearchCallRaw), snapshot: `,"output":[` + testWebSearchCallRaw + `]`, replay: []string{testWebSearchCallRaw}, wantContinuation: true},
		{name: "mixed output with hosted search omitted", itemEvents: done(testWebSearchCallRaw, final), snapshot: mixedSnapshot, replay: []string{normalizedFinal}},
		{name: "mixed output with exact replay", itemEvents: done(testWebSearchCallRaw, final), snapshot: mixedSnapshot, replay: []string{testWebSearchCallRaw, final}, wantContinuation: true},
		{name: "normalized final without hosted search", itemEvents: done(final), replay: []string{normalizedFinal}, wantContinuation: true},
		{name: "native discovery omitted", itemEvents: done(discovery)},
		{name: "native discovery added without done", itemEvents: []string{`{"type":"response.output_item.added","item":` + discovery + `}`}},
		{name: "native discovery omitted on a durable provider", itemEvents: done(discovery), durable: true},
		{name: "terminal-only hosted search omitted", snapshot: `,"output":[` + testWebSearchCallRaw + `]`},
		{name: "terminal partly replayed", itemEvents: done(final), snapshot: `,"output":[` + final + `,` + testWebSearchCallRaw + `]`, replay: []string{final}},
		{name: "terminal-only final replayed", snapshot: `,"output":[` + final + `]`, replay: []string{final}, wantContinuation: true},
		{name: "empty completion", wantContinuation: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan wireRequest, 1)
			upgrader := websocket.Upgrader{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Errorf("upgrade: %v", err)
					return
				}
				defer conn.Close()
				defer close(requests)
				if _, _, err := conn.ReadMessage(); err != nil {
					t.Errorf("read first request: %v", err)
					return
				}
				for _, event := range tc.itemEvents {
					if err := conn.WriteMessage(websocket.TextMessage, []byte(event)); err != nil {
						t.Errorf("write output item: %v", err)
						return
					}
				}
				if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"first"`+tc.snapshot+`}}`)); err != nil {
					t.Errorf("write completion: %v", err)
					return
				}
				var req wireRequest
				if err := conn.ReadJSON(&req); err != nil {
					t.Errorf("read second request on warm socket: %v", err)
					return
				}
				requests <- req
				if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"second"}}`)); err != nil {
					t.Errorf("write second completion: %v", err)
				}
			}))
			defer server.Close()
			client := &ResponsesClient{BaseURL: server.URL, UseWebSocket: true, WebSocketServerState: !tc.durable, DisableServerState: !tc.durable}
			defer client.ResetConversation()
			initial := []ResponsesInputItem{{Type: "message", Role: "user", Content: "initial"}}
			full := append([]ResponsesInputItem(nil), initial...)
			for _, item := range tc.replay {
				full = append(full, ResponsesInputItem{Raw: json.RawMessage(item)})
			}
			full = append(full, ResponsesInputItem{Type: "message", Role: "user", Content: "follow-up"})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for _, input := range [][]ResponsesInputItem{initial, full} {
				s, err := client.Stream(ctx, ResponsesRequest{Model: "gpt-test", SessionID: "session", Input: input, Stream: true}, false)
				must.NoErr(t, err)
				defer s.Close()
				for {
					event, err := s.Recv()
					if err != nil || event.Type == EventError {
						t.Fatalf("stream error: %v, %v", err, event.Err)
					}
					if event.Type == EventDone {
						break
					}
				}
			}
			got, ok := <-requests
			if !ok {
				t.Fatal("missing second request")
			}
			wantID, wantInput := "", full
			if tc.wantContinuation {
				wantID, wantInput = "first", full[len(full)-1:]
			}
			if got.PreviousResponseID != wantID || string(got.Input) != toJSON(wantInput) {
				t.Fatalf("second request: previous_response_id=%q input=%s, want id=%q input=%s", got.PreviousResponseID, got.Input, wantID, toJSON(wantInput))
			}
		})
	}
}
