package forwardhttp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestRequestContext(t *testing.T) {
	const timeout = 15 * time.Minute
	for _, tc := range []struct {
		name  string
		parts []time.Duration // when the response starts, and then sends something
		want  time.Duration
	}{
		{"never responds", nil, timeout},
		{"starts and stalls", []time.Duration{14 * time.Minute}, 29 * time.Minute},
		{"keeps sending", []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute}, 45 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := time.Now()
				time.Sleep(3 * time.Minute) // Time already spent on the request counts.
				ctx, cancel, lifetime := RequestContext(t.Context(), started, timeout)
				defer cancel()
				body := io.NopCloser(bytes.NewReader(make([]byte, 100)))
				for i, at := range tc.parts {
					time.Sleep(time.Until(started.Add(at)))
					if i == 0 {
						body = lifetime.Responding(body)
					} else if _, err := body.Read(make([]byte, 1)); err != nil {
						t.Fatal(err)
					}
				}
				<-ctx.Done()
				if lived := time.Since(started); lived != tc.want || context.Cause(ctx) != context.DeadlineExceeded {
					t.Errorf("ended after %v: %v", lived, context.Cause(ctx))
				}
			})
		})
	}
}

func TestRequestContextWithoutData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel, lifetime := RequestContext(t.Context(), time.Now(), 15*time.Minute)
		defer cancel()
		body := lifetime.Responding(io.NopCloser(bytes.NewReader(nil)))
		time.Sleep(10 * time.Minute)
		if _, err := body.Read(make([]byte, 1)); err != io.EOF {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if context.Cause(ctx) != context.DeadlineExceeded {
			t.Error("a read without data started the timeout again")
		}
	})
}

func TestWebSocketLifetime(t *testing.T) {
	const timeout = 15 * time.Minute
	type message struct {
		at         time.Duration
		responding bool
	}
	every := func(step, until time.Duration, responding bool) (out []message) {
		for at := step; at <= until; at += step {
			out = append(out, message{at, responding})
		}
		return out
	}
	for _, tc := range []struct {
		name     string
		timeout  time.Duration
		messages []message
		unknown  bool
		want     time.Duration
	}{
		{name: "never used", want: timeout},
		{name: "unused since", messages: []message{{at: 10 * time.Minute}}, want: 25 * time.Minute},
		{name: "old and unused", messages: []message{{at: 40 * time.Minute}}, want: 45 * time.Minute, timeout: 45 * time.Minute},
		{name: "old while responding", messages: append(every(time.Minute, 70*time.Minute, true), message{at: 70*time.Minute + time.Second}), want: 70*time.Minute + time.Second},
		{name: "response stopped sending", messages: every(time.Minute, 50*time.Minute, true), want: 65 * time.Minute},
		{name: "used throughout", messages: every(time.Minute, 2*time.Hour, false), want: 45 * time.Minute},
		{name: "can't tell", messages: every(time.Minute, 2*time.Hour, true), unknown: true, want: time.Hour},
		{name: "long request timeout", timeout: 24 * time.Hour, messages: every(time.Minute, 50*time.Minute, true), want: 110 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				if tc.timeout == 0 {
					tc.timeout = timeout
				}
				opened := time.Now()
				ctx, cancel, lifetime := RequestContext(t.Context(), opened, tc.timeout)
				defer cancel()
				lifetime.Activity = func() (last time.Time, responding, ok bool) {
					last = opened
					for _, m := range tc.messages {
						if m.at <= time.Since(opened) {
							last, responding = opened.Add(m.at), m.responding
						}
					}
					return last, responding, !tc.unknown
				}
				lifetime.Connected(nil)
				<-ctx.Done()
				// The watcher looks once a minute; reads are immediate.
				if lived := time.Since(opened); lived < tc.want || lived > tc.want+time.Minute || context.Cause(ctx) != context.DeadlineExceeded {
					t.Errorf("closed after %v: %v, want %v", lived, context.Cause(ctx), tc.want)
				}
			})
		})
	}
}

func TestWebSocketRetiresOnReadAfterResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var responding atomic.Bool
		responding.Store(true)
		ctx, cancel, lifetime := RequestContext(t.Context(), time.Now(), 15*time.Minute)
		defer cancel()
		lifetime.Activity = func() (time.Time, bool, bool) { return time.Now(), responding.Load(), true }
		conn := lifetime.Connected(struct {
			io.Reader
			io.WriteCloser
		}{Reader: bytes.NewReader([]byte("ab"))})
		time.Sleep(50 * time.Minute)
		p := make([]byte, 1)
		if n, err := conn.Read(p); n != 1 || err != nil || ctx.Err() != nil {
			t.Fatalf("read during a response: %d, %v, %v", n, err, ctx.Err())
		}
		responding.Store(false) // That was the end of it.
		if n, err := conn.Read(p); n != 0 || !errors.Is(err, net.ErrClosed) || context.Cause(ctx) != context.DeadlineExceeded {
			t.Fatalf("read after a response: %d, %v, %v", n, err, context.Cause(ctx))
		}
	})
}
