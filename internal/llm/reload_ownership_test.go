package llm

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/restart"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestReloadWaitsForStreamProducerNotStreamClose(t *testing.T) {
	t.Parallel()
	c := &restart.Coordinator{Timeout: time.Second}
	ctx, release, _ := c.Enter(context.Background())
	started, finish := make(chan struct{}), make(chan struct{})
	stream := newEventStream(ctx, func(context.Context, eventSender) error { close(started); <-finish; return nil })
	<-started
	replaced := make(chan struct{}, 1)
	stop, err := c.Bind(context.Background(), func(context.Context) error { replaced <- struct{}{}; return errors.New("fixture exec") })
	must.NoErr(t, err)
	defer stop()
	c.Request()
	closed := make(chan struct{})
	go func() { _ = stream.Close(); close(closed) }()
	release()
	select {
	case <-replaced:
		t.Fatal("stream close was mistaken for producer exit")
	default:
	}
	close(finish)
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("stream close did not join")
	}
	select {
	case <-replaced:
	case <-time.After(time.Second):
		t.Fatal("producer exit did not release ownership")
	}
}
