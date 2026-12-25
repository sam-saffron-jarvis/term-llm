package llm

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestNewEventStreamReturnsRunErrorAfterBufferedEventsWhenBufferIsFull(t *testing.T) {
	filled := make(chan struct{})
	wantErr := errors.New("boom")
	bufSize := 0

	stream := newEventStream(context.Background(), func(ctx context.Context, send eventSender) error {
		bufSize = cap(send.ch)
		for range bufSize {
			send.Send(core.Event{Type: core.EventTextDelta, Text: "x"})
		}
		close(filled)
		return wantErr
	})

	<-filled

	for i := range bufSize {
		event, err := stream.Recv()
		if err != nil {
			t.Fatalf("Recv() %d error = %v", i, err)
		}
		if event.Type == core.EventError {
			t.Fatalf("Recv() %d unexpectedly returned error event: %v", i, event.Err)
		}
	}

	event, err := stream.Recv()
	must.NoErr(t, err, "Recv() terminal error")
	if event.Type != core.EventError {
		t.Fatalf("Recv() terminal event type = %v, want %v", event.Type, core.EventError)
	}
	if !errors.Is(event.Err, wantErr) {
		t.Fatalf("Recv() terminal event error = %v, want %v", event.Err, wantErr)
	}

	event, err = stream.Recv()
	if err != io.EOF {
		t.Fatalf("final Recv() error = %v, want %v (event=%+v)", err, io.EOF, event)
	}
}
