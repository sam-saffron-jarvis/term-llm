package usagetap

import (
	"bytes"
	"strings"
	"testing"
)

func maskedRequestFrame(op byte, fin bool, body string) []byte {
	key := []byte{1, 2, 3, 4}
	payload := []byte(body)
	for i := range payload {
		payload[i] ^= key[i%len(key)]
	}
	wire := frame(op, fin, payload)
	wire[1] |= 128
	head := len(wire) - len(payload)
	return append(append(bytes.Clone(wire[:head]), key...), payload...)
}

func TestWebSocketRequestTierMatchedPerTurn(t *testing.T) {
	w := NewWebSocket(New(Responses, JSON))
	var turns []WebSocketTurn
	w.SetTurnObserver(func(turn WebSocketTurn) { turns = append(turns, turn) })
	feed := func(op byte, fin bool, body string) {
		wire := maskedRequestFrame(op, fin, body)
		for i := range wire {
			w.FeedClient(wire[i : i+1])
		}
		if !bytes.Equal(wire, maskedRequestFrame(op, fin, body)) {
			t.Fatal("mutated client frame")
		}
	}
	feed(1, false, `{"type":"response.create","input":"`+strings.Repeat("x", 130)+`", "service_`)
	feed(9, true, "ping")
	feed(0, true, `tier":"priority"}`)
	w.Feed(frame(1, true, []byte(`{"type":"response.created","response":{"id":"first"}}`)))
	feed(1, true, `{"type":"response.create","service_tier":"ultrafast"}`)
	w.Feed(frame(1, true, []byte(`{"type":"response.created","response":{"id":"second"}}`)))
	w.Feed(frame(1, true, tierResponse("second", "model", "default")))
	w.Feed(frame(1, true, tierResponse("first", "model", "default")))
	w.Finish(true)
	if len(turns) != 2 {
		t.Fatalf("expected two turns, got %+v", turns)
	}
	for i, want := range []string{"ultrafast", "priority"} {
		turn := turns[i]
		if turn.RequestMeta == nil || turn.RequestMeta.State != "observed" || turn.RequestMeta.ServiceTier != want || turn.Usage.Tier != "default" {
			t.Fatalf("turn %d did not preserve both tier identities: %+v", i, turn)
		}
	}
}

func TestWebSocketRequestTierUnavailableDoesNotGuess(t *testing.T) {
	create := maskedRequestFrame(1, true, `{"type":"response.create","service_tier":"ultrafast"}`)
	for _, tc := range []struct {
		name        string
		client      []byte
		serverError bool
	}{
		{"overlap before acknowledgement", append(bytes.Clone(create), create...), false},
		{"malformed client JSON", maskedRequestFrame(1, true, `{"type":"response.create","service_tier":"ultrafast","service_tier":"default"}`), false},
		{"unmasked client text", frame(1, true, []byte(`{"type":"response.create","service_tier":"ultrafast"}`)), false},
		{"server error before creation", create, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := NewWebSocket(New(Responses, JSON))
			var turns []WebSocketTurn
			w.SetTurnObserver(func(turn WebSocketTurn) { turns = append(turns, turn) })
			w.FeedClient(tc.client)
			if tc.serverError {
				w.Feed(frame(1, true, []byte(`{"type":"error"}`)))
			}
			w.Feed(frame(1, true, []byte(`{"type":"response.created","response":{"id":"one"}}`)))
			w.Feed(frame(1, true, tierResponse("one", "model", "default")))
			w.Finish(true)
			if len(turns) != 1 || turns[0].RequestMeta != nil || !turns[0].RequestedAt.IsZero() || turns[0].Usage.Source != Reported {
				t.Fatalf("ambiguous request attributed or reported response discarded: %+v", turns)
			}
		})
	}
}

func TestWebSocketMessageAdmissionTracksFrameBoundaries(t *testing.T) {
	w := NewWebSocket(New(Responses, JSON))
	w.SetTurnObserver(func(WebSocketTurn) {})
	create := maskedRequestFrame(1, false, `{"type":"response.`)
	ping := maskedRequestFrame(9, true, "ping")
	continuation := maskedRequestFrame(0, true, `create"}`)
	// Arbitrary splits must not let a control frame start a turn, or allow
	// a second data message to hide behind a pong in the same write.
	checks := 0
	for _, b := range bytes.Join([][]byte{create, ping, continuation}, nil) {
		if w.FeedClient([]byte{b}) {
			checks++
		}
	}
	if checks != 1 {
		t.Fatalf("got %d admissions, want one", checks)
	}
	if !w.FeedClient(append(maskedRequestFrame(10, true, "pong"), create...)) {
		t.Fatal("missed a new turn after a control frame")
	}
}
