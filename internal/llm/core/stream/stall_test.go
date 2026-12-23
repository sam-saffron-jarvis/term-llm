package stream

import (
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"
)

func TestLimitStalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream, body := io.Pipe()
		defer body.Close()
		go func() {
			for range 5 {
				time.Sleep(4 * time.Minute)
				_, _ = body.Write([]byte(":"))
			}
		}()
		limited := LimitStalls(upstream, "Test SSE")
		started := time.Now()
		p := make([]byte, 8)
		for range 5 {
			if n, err := limited.Read(p); n != 1 || err != nil {
				t.Fatalf("read %d bytes, %v after %v", n, err, time.Since(started))
			}
			time.Sleep(time.Minute) // A slow consumer isn't a stall.
		}
		waiting := time.Now()
		n, err := limited.Read(p)
		var incomplete *StreamIncompleteError
		if waited := time.Since(waiting); n != 0 || !errors.As(err, &incomplete) || waited != StallTimeout {
			t.Fatalf("read %d bytes, %v after %v", n, err, waited)
		}
		if want := "Test SSE closed before terminal event: nothing received for 5m0s"; err.Error() != want {
			t.Errorf("error = %q, want %q", err, want)
		}
		if _, err := body.Write([]byte("late")); err == nil {
			t.Error("the stalled response is still open")
		}
	})
}

func TestLimitStallsKeepsOtherErrors(t *testing.T) {
	want := errors.New("connection reset")
	upstream, body := io.Pipe()
	_ = body.CloseWithError(want)
	limited := LimitStalls(upstream, "Test SSE")
	if _, err := limited.Read(make([]byte, 1)); err != want {
		t.Errorf("error = %v, want %v", err, want)
	}
	if err := limited.Close(); err != nil {
		t.Error(err)
	}
}
