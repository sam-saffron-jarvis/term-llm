package agentprogress

import (
	"context"
	"testing"
)

func TestWaitReturnsOnAnyCompletionChannel(t *testing.T) {
	ctx := context.Background()
	started := make(chan struct{})
	doneCh := make(chan struct{})
	result := make(chan struct {
		settled bool
		err     error
	}, 1)
	go func() {
		settled, err := Wait(ctx, func() ([]<-chan struct{}, bool, error) {
			close(started)
			return []<-chan struct{}{doneCh}, false, nil
		})
		result <- struct {
			settled bool
			err     error
		}{settled, err}
	}()
	<-started
	close(doneCh)
	got := <-result
	if got.err != nil || got.settled {
		t.Fatalf("Wait after completion = settled=%v err=%v", got.settled, got.err)
	}
}

func TestWaitReturnsSettledAndHonorsCancellation(t *testing.T) {
	settled, err := Wait(context.Background(), func() ([]<-chan struct{}, bool, error) {
		return nil, true, nil
	})
	if err != nil || !settled {
		t.Fatalf("settled Wait = %v, %v", settled, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Wait(ctx, func() ([]<-chan struct{}, bool, error) {
		return nil, false, nil
	}); err == nil {
		t.Fatal("cancelled Wait did not report context error")
	}
}
