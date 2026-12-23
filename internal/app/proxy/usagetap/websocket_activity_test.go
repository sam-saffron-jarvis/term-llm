package usagetap

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestWebSocketActivity(t *testing.T) {
	type step struct {
		name       string
		client     bool
		wire       []byte
		quiet      bool // not a message
		responding bool
	}
	client := func(name, message string, responding bool) step {
		return step{name: name, client: true, wire: maskedRequestFrame(1, true, message), responding: responding}
	}
	server := func(name, event string, responding bool) step {
		return step{name: name, wire: frame(1, true, []byte(event)), responding: responding}
	}
	inLane := func(lane, event, id string, responding bool) step {
		return server(event+" "+id, `{"type":"response.`+event+`",`+lane+`"response":{"id":"`+id+`"}}`, responding)
	}
	created := func(id string) step { return inLane("", "created", id, true) }
	completed := func(id string, responding bool) step { return inLane("", "completed", id, responding) }
	request := client("request", `{"type":"response.create"}`, true)
	failed := func(responding bool) step { return server("error", `{"type":"error"}`, responding) }
	limits := func(responding bool) step { return server("limits", `{"type":"codex.rate_limits"}`, responding) }
	steered := server("steered", `{"type":"response.steer.accepted","steer":{"previous_response_id":"a"}}`, true)
	image := step{name: "image", wire: frame(1, true, make([]byte, MaxEventBytes+1)), responding: true}
	ping := func(responding bool) step {
		return step{name: "ping", wire: frame(9, true, nil), quiet: true, responding: responding}
	}
	const planner, critic = `"stream_id":"planner",`, `"stream_id":"critic",`

	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{"one after another", []step{
			ping(false), request, ping(true), limits(true), created("a"), inLane("", "in_progress", "a", true),
			server("delta", `{"type":"response.output_text.delta"}`, true), ping(true), completed("a", false), limits(false), ping(false),
			{name: "pong", client: true, wire: maskedRequestFrame(10, true, ""), quiet: true}, client("cancel", `{"type":"response.cancel"}`, false),
			request, created("b"), inLane("", "cancelled", "b", false),
		}},
		{"rejected request", []step{request, failed(false), request, created("a"), completed("a", false)}},
		{"rejected during a response", []step{request, created("a"), request, failed(true), completed("a", false)}},
		{"requests at once", []step{request, request, created("a"), completed("a", true), completed("a", true), created("b"), completed("b", false)}},
		{"request during a response", []step{request, created("a"), request, completed("a", true), created("b"), completed("b", false)}},
		{"in parallel", []step{
			request, inLane(planner, "created", "a", true), request, inLane(critic, "created", "b", true),
			inLane(critic, "completed", "b", true), inLane(critic, "completed", "b", true), inLane(planner, "completed", "a", false),
		}},
		{"steered", []step{request, created("a"), client("steer", `{"type":"response.steer"}`, true), steered, inLane("", "incomplete", "a", true), created("b"), completed("b", false)}},
		{"steered before a tool call", []step{request, created("a"), steered, completed("a", true), request, created("b"), completed("b", false)}},
		{"no response IDs", []step{
			request, server("created", `{"type":"response.created"}`, true), server("completed", `{"type":"response.completed","response":{}}`, false),
			request, server("created", `{"type":"response.created"}`, true), server("completed", `{"type":"response.completed","response":{}}`, false),
		}},
		{"no start", []step{request, completed("a", false)}},
		{"message too large to read", []step{request, created("a"), image, completed("a", false), request, created("b"), completed("b", false)}},
		{"end too large to read", []step{request, created("a"), image, request, created("b"), completed("b", false)}},
		{"request too large to read", []step{
			{name: "request", client: true, wire: maskedRequestFrame(1, true, strings.Repeat("x", MaxEventBytes+1)), responding: true},
			limits(true), created("a"), completed("a", false),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := NewWebSocket(New(Responses, JSON))
				if _, _, ok := w.Activity(); ok {
					t.Error("claims to follow responses without an observer")
				}
				w.SetTurnObserver(func(WebSocketTurn) {})
				message := time.Now()
				for i, step := range tc.steps {
					time.Sleep(time.Second)
					if !step.quiet {
						message = time.Now()
					}
					if step.client {
						w.FeedClient(step.wire)
					} else {
						w.Feed(step.wire)
					}
					if last, responding, ok := w.Activity(); !last.Equal(message) || responding != step.responding || !ok {
						t.Fatalf("step %d, %s: last message %v ago, responding %t, ok %t", i, step.name, time.Since(last), responding, ok)
					}
				}
			})
		})
	}
}

func TestWebSocketActivityWithoutRequests(t *testing.T) {
	request := maskedRequestFrame(1, true, `{"type":"response.create"}`)
	for name, lose := range map[string]func(*WebSocket){
		"unreadable": func(w *WebSocket) { w.FeedClient(maskedRequestFrame(2, true, "binary")) },
		"not sent":   func(w *WebSocket) { w.FeedClient(request[:3]); w.LoseClientRequests() },
	} {
		t.Run(name, func(t *testing.T) {
			w := NewWebSocket(New(Responses, JSON))
			w.SetTurnObserver(func(WebSocketTurn) {})
			lose(w)
			for _, step := range []struct {
				wire       []byte
				client     bool
				responding bool
			}{
				{request, true, false},
				{frame(1, true, []byte(`{"type":"response.created","response":{"id":"a"}}`)), false, true},
				{frame(1, true, []byte(`{"type":"response.completed","response":{"id":"a"}}`)), false, false},
			} {
				if step.client {
					w.FeedClient(step.wire)
				} else {
					w.Feed(step.wire)
				}
				if _, responding, ok := w.Activity(); responding != step.responding || !ok {
					t.Errorf("after %q: responding %t, ok %t", step.wire, responding, ok)
				}
			}
		})
	}
}

func TestWebSocketActivityUnknown(t *testing.T) {
	for name, wire := range map[string][]byte{
		"binary":    frame(2, true, []byte("binary")),
		"long lane": frame(1, true, []byte(`{"type":"response.created","stream_id":"`+strings.Repeat("x", 257)+`"}`)),
	} {
		t.Run(name, func(t *testing.T) {
			w := NewWebSocket(New(Responses, JSON))
			w.SetTurnObserver(func(WebSocketTurn) {})
			w.Feed(wire)
			if _, _, ok := w.Activity(); ok {
				t.Error("claims to follow a protocol it can't read")
			}
		})
	}
}
