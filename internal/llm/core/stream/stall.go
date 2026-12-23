package stream

import (
	"fmt"
	"io"
	"sync/atomic"
	"time"
)

// StallTimeout is how long a hosted model may send nothing before its response
// counts as lost. Codex and Claude Code wait just as long.
const StallTimeout = 5 * time.Minute

// SelfHostedStartTimeout is how long a self-hosted model may take to start its
// response, as it may not send anything until it has read the whole prompt.
// Retries end after this long too, so a request that reaches it isn't repeated.
const SelfHostedStartTimeout = 30 * time.Minute

// LimitStalls returns body, but closes it once a read has waited for StallTimeout.
// That read fails with a StreamIncompleteError, so the request is retried like one
// whose response was cut short.
//
// Everything received counts, even a ping: Claude can send only those for minutes
// while it writes a long tool call. Don't limit self-hosted models. They can take
// longer to read a prompt or to write a tool call, and send no pings. The wait for
// a response to start isn't covered: every HTTP client limits that itself.
func LimitStalls(body io.ReadCloser, transport string) io.ReadCloser {
	b := &stallLimitedBody{ReadCloser: body, transport: transport}
	b.timer = time.AfterFunc(StallTimeout, func() {
		b.stalled.Store(true)
		_ = body.Close()
	})
	b.timer.Stop()
	return b
}

type stallLimitedBody struct {
	io.ReadCloser
	transport string
	timer     *time.Timer // runs only during a read, so a slow consumer doesn't count
	stalled   atomic.Bool
}

func (b *stallLimitedBody) Read(p []byte) (int, error) {
	b.timer.Reset(StallTimeout)
	n, err := b.ReadCloser.Read(p)
	b.timer.Stop()
	if err != nil && b.stalled.Load() {
		err = &StreamIncompleteError{Transport: b.transport, Err: fmt.Errorf("nothing received for %v", StallTimeout)}
	}
	return n, err
}
