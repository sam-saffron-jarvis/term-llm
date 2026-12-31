package uv

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
)

func TestCancelWhileSendingInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		events := make(chan Event)
		done := make(chan error, 1)
		reader := NewTerminalReader(strings.NewReader("ab"), "xterm")
		go func() { done <- reader.StreamEvents(ctx, events) }()
		<-events
		synctest.Wait() // The event loop stopped receiving before the second key.
		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		default:
			<-events // Let the blocked sender exit before failing the test.
			t.Fatal("cancellation did not unblock event delivery")
		}
	})
}
