package forwardhttp

import (
	"context"
	"io"
	"net"
	"time"
)

const (
	// websocketLifetime closes a WebSocket whose responses can't be followed.
	websocketLifetime = time.Hour
	// websocketRetireAge closes one whose responses can, in the next gap between
	// them. OpenAI cuts connections off at 60 minutes, even during a response, so
	// one that is still running at this age has another 15 minutes to finish.
	websocketRetireAge = 45 * time.Minute
)

// Lifetime decides when to give up on a request. Its response has to start within
// the request timeout. After that only silence counts, however long it takes.
type Lifetime struct {
	// Activity follows a WebSocket, which carries many responses. It returns when
	// a message last passed, whether a response is running, and whether it can
	// tell. Otherwise only websocketLifetime applies.
	Activity func() (last time.Time, responding, ok bool)

	ctx     context.Context
	cancel  context.CancelCauseFunc
	silence *time.Timer
	started time.Time
	timeout time.Duration
}

// RequestContext returns a context that ends with the cause
// context.DeadlineExceeded once the request's lifetime is over.
func RequestContext(parent context.Context, started time.Time, timeout time.Duration) (context.Context, context.CancelFunc, *Lifetime) {
	l := &Lifetime{started: started, timeout: timeout}
	l.ctx, l.cancel = context.WithCancelCause(parent)
	l.silence = time.AfterFunc(time.Until(started.Add(timeout)), l.expire)
	return l.ctx, func() { l.silence.Stop(); l.cancel(nil) }, l
}

func (l *Lifetime) expire() { l.cancel(context.DeadlineExceeded) }

// Responding returns the body of a response that has started. Everything it
// receives, even a ping, starts the timeout again.
func (l *Lifetime) Responding(body io.ReadCloser) io.ReadCloser {
	l.silence.Reset(l.timeout)
	return &respondingBody{body, l}
}

type respondingBody struct {
	io.ReadCloser
	lifetime *Lifetime
}

func (b *respondingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 && b.lifetime.ctx.Err() == nil {
		b.lifetime.silence.Reset(b.lifetime.timeout)
	}
	return n, err
}

// Connected returns a WebSocket that is open. It closes when it goes unused or,
// once old, between responses, but not while one is still sending.
func (l *Lifetime) Connected(conn io.ReadWriteCloser) io.ReadWriteCloser {
	l.silence.Stop()
	l.timeout = min(l.timeout, websocketLifetime)
	go l.watch()
	return &limitedSocket{conn, l}
}

// due returns when to close a WebSocket, as things stand.
func (l *Lifetime) due() time.Time {
	if l.Activity != nil {
		if last, responding, ok := l.Activity(); ok {
			unused, retire := last.Add(l.timeout), l.started.Add(websocketRetireAge)
			if responding || unused.Before(retire) {
				return unused
			}
			return retire
		}
	}
	return l.started.Add(websocketLifetime)
}

func (l *Lifetime) watch() {
	for {
		wait := time.Until(l.due())
		if wait <= 0 {
			l.expire()
			return
		}
		select {
		case <-l.ctx.Done():
			return
		case <-time.After(min(wait, time.Minute)): // The end of a response can bring it forward.
		}
	}
}

type limitedSocket struct {
	io.ReadWriteCloser
	lifetime *Lifetime
}

// Read closes an old connection as soon as the end of a response has been passed
// on. The next request often follows within milliseconds, too soon for watch.
func (s *limitedSocket) Read(p []byte) (int, error) {
	if time.Until(s.lifetime.due()) <= 0 {
		s.lifetime.expire()
		return 0, net.ErrClosed
	}
	return s.ReadWriteCloser.Read(p)
}
