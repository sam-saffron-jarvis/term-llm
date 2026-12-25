package liveclient

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/live"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type delegationHost struct {
	available bool
	bound     string
	busy      bool
	done      chan struct{}
	result    *DelegationResult
	abandoned bool
	began     []string
	finished  string
	resent    string
}

func (h *delegationHost) Available() bool           { return h.available }
func (h *delegationHost) ResultID(id string) string { return "device_" + id }
func (h *delegationHost) BoundSession() string      { return h.bound }
func (h *delegationHost) Busy(string) bool          { return h.busy }
func (h *delegationHost) BeginDelegation(id, sessionID, input string) (<-chan struct{}, error) {
	h.began = []string{id, sessionID, input}
	return h.done, nil
}
func (h *delegationHost) FinishDelegation(id string) (*DelegationResult, bool) {
	h.finished = id
	return h.result, h.abandoned
}
func (h *delegationHost) ResendDelegation(id string) {
	h.resent = id
	h.result = &DelegationResult{Output: "device answer"}
	close(h.done)
}

func TestDelegatorValidatesBeforePublishing(t *testing.T) {
	for _, tc := range []struct {
		name, id, input, bound string
		available, busy        bool
		want                   string
	}{
		{name: "empty input", want: "the voice delegation contained no request"},
		{name: "unavailable", input: "work", want: "the session runtime is unavailable"},
		{name: "missing identifier", available: true, input: "work", want: "the voice delegation has no identifier the device can answer"},
		{name: "unbound", available: true, id: "request", input: "work", want: "the live call is not bound to a chat session"},
		{name: "busy", available: true, busy: true, id: "request", input: "work", bound: "chat", want: live.ErrDelegationBusy.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := &delegationHost{available: tc.available, bound: tc.bound, busy: tc.busy}
			err := NewDelegator(host, time.Hour, time.Hour).Run(context.Background(), live.DelegationRequest{ID: tc.id, Input: tc.input}, nil)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if host.began != nil || host.finished != "" {
				t.Fatalf("invalid request touched mailbox: %+v", host)
			}
		})
	}
}

func TestDelegatorResendsThroughHostAndUsesCapturedBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := &delegationHost{available: true, bound: "chat", done: make(chan struct{})}
		var spoken live.DelegationChunk
		must.NoErr(t, NewDelegator(host, time.Second, time.Hour).Run(context.Background(), live.DelegationRequest{ID: " request ", Input: " do work "}, func(chunk live.DelegationChunk) { spoken = chunk }))
		if strings.Join(host.began, "/") != "device_request/chat/do work" || host.resent != "device_request" || host.finished != "device_request" {
			t.Fatalf("mailbox calls = %+v", host)
		}
		if spoken.Channel != live.ChannelSpeakable || spoken.Text != "device answer" {
			t.Fatalf("spoken result = %+v", spoken)
		}
	})
}

func TestDelegatorTerminalResultPrecedesWaitCancellation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		result    *DelegationResult
		abandoned bool
		want      string
	}{
		{name: "accepted", result: &DelegationResult{Output: "answer"}},
		{name: "device failure", result: &DelegationResult{Error: "device failed"}, want: "device failed"},
		{name: "call ended", abandoned: true, want: "the live call ended before the device answered"},
		{name: "cancelled", want: context.Canceled.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := &delegationHost{available: true, bound: "chat", done: make(chan struct{}), result: tc.result, abandoned: tc.abandoned}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			var text string
			err := NewDelegator(host, time.Hour, time.Hour).Run(ctx, live.DelegationRequest{ID: "request", Input: "work"}, func(chunk live.DelegationChunk) { text = chunk.Text })
			if tc.want == "" {
				if err != nil || text != "answer" {
					t.Fatalf("answer = %q, %v", text, err)
				}
			} else if err == nil || err.Error() != tc.want || text != "" {
				t.Fatalf("answer = %q, %v, want %q", text, err, tc.want)
			}
			if host.finished != "device_request" {
				t.Fatal("waiter was not retired")
			}
		})
	}
}

func TestDelegatorTimeoutRetiresWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := &delegationHost{available: true, bound: "chat", done: make(chan struct{})}
		err := NewDelegator(host, time.Hour, time.Second).Run(context.Background(), live.DelegationRequest{ID: "request", Input: "work"}, nil)
		if err == nil || err.Error() != "the device did not answer this request in time" || host.finished != "device_request" {
			t.Fatalf("timeout = %v, mailbox = %+v", err, host)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("device timeout changed into a request-context timeout")
		}
	})
}
