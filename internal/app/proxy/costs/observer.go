package costs

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"

	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/app/proxy/requesthistory"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
)

// ObserveResponseUsage is the Service.ResponseTap hook. The server must close
// the response body before reading or persisting the terminal Record. Usage is
// assigned only at Close, never while streaming or from a request body.
func ObserveResponseUsage(route providerplan.Route, resp *http.Response, record *requesthistory.Record) {
	if record == nil {
		return
	}
	NewUsageObserver(route, resp, func(u usagetap.ObservedUsage) { record.Usage = &u; record.ResponseMeta = u.ResponseMeta })
}

// NewUsageObserver replaces resp.Body with a bounded byte-preserving observer.
// It publishes exactly once, on Close, and preserves io.ReadWriteCloser for 101
// responses. publish must synchronously store the value before terminal ledger
// finish; its panic is isolated from forwarding. Install only on usage:auto.
//
// Request headers must negotiate identity encoding. Unexpected Content-Encoding
// and WS extensions are unknown; this observer does not decompress or launch
// goroutines. Completion requires EOF, no read failure, and no request-context
// cancellation for HTTP. Responses WebSockets instead recognize matched
// provider turn starts and terminals when the socket ends at a frame boundary.
func NewUsageObserver(route providerplan.Route, resp *http.Response, publish func(usagetap.ObservedUsage)) {
	if resp == nil || resp.Body == nil {
		return
	}
	tap, protocol := selectUsageTap(route, resp)
	ctx := context.Background()
	if resp.Request != nil {
		ctx = resp.Request.Context()
	}
	body := &usageObserverBody{body: resp.Body, tap: tap, protocol: protocol, ctx: ctx, publish: publish}
	if enc := strings.TrimSpace(strings.Join(resp.Header.Values("Content-Encoding"), ",")); enc != "" && !strings.EqualFold(enc, "identity") {
		body.disabled = true
	}
	if resp.StatusCode == http.StatusSwitchingProtocols {
		if strings.TrimSpace(strings.Join(resp.Header.Values("Sec-WebSocket-Extensions"), ",")) != "" {
			body.disabled = true
		}
		if duplex, ok := resp.Body.(io.ReadWriteCloser); ok {
			resp.Body = &usageObserverDuplex{usageObserverBody: body, writer: duplex}
			return
		}
		body.disabled = true
	}
	resp.Body = body
}

func selectUsageTap(route providerplan.Route, resp *http.Response) (usagetap.Tap, usagetap.Protocol) {
	return usagetap.ForHTTPResponse(route.Upstream, route.Usage != "off", resp)
}

type usageObserverBody struct {
	body                              io.ReadCloser
	tap                               usagetap.Tap
	protocol                          usagetap.Protocol
	ctx                               context.Context
	publish                           func(usagetap.ObservedUsage)
	mu                                sync.Mutex
	eof, readFailed, closed, disabled bool
	once                              sync.Once
	closeErr                          error
}

func (b *usageObserverBody) Read(p []byte) (n int, err error) {
	n, err = b.body.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return n, err
	}
	if n > 0 && !b.disabled {
		b.feed(p[:n])
	}
	if err == io.EOF {
		b.eof = true
	} else if err != nil {
		b.readFailed = true
	}
	return n, err
}
func (b *usageObserverBody) feed(data []byte) {
	defer func() {
		if recover() != nil {
			b.disabled = true
		}
	}()
	b.tap.Feed(data)
}

var unknownUsageValue = usagetap.New("", usagetap.JSON).Finish(false)

func (b *usageObserverBody) finish() (u usagetap.Usage) {
	u = unknownUsageValue
	defer func() {
		if recover() != nil {
			u = unknownUsageValue
		}
	}()
	if !b.disabled {
		u = b.tap.Finish(b.eof && !b.readFailed && b.ctx.Err() == nil)
	}
	return u
}
func (b *usageObserverBody) Close() error {
	b.once.Do(func() {
		// Close underlying first to release any blocked Read. We never hold mu over
		// transport operations. A concurrent read that loses this race is omitted,
		// conservatively leaving partial/unknown evidence rather than a false total.
		b.closeErr = b.body.Close()
		b.mu.Lock()
		b.closed = true
		u := b.finish()
		metadata := usagetap.DiagnosticSnapshot(b.tap, !b.disabled)
		b.tap = nil // release bounded parser buffers even after a recovered panic
		b.mu.Unlock()
		if b.publish != nil {
			func() {
				defer func() { _ = recover() }()
				b.publish(usagetap.ObservedUsage{Usage: u, Protocol: b.protocol, ResponseMeta: metadata})
			}()
		}
	})
	return b.closeErr
}

// ResponsesWebSocket returns the tap observing a Responses WebSocket body that
// NewUsageObserver installed. It reports false when its turns cannot be observed.
// Install the optional new-message check before the first read or write.
func ResponsesWebSocket(body io.ReadCloser, allowMessage func() bool) (*usagetap.WebSocket, bool) {
	duplex, ok := body.(*usageObserverDuplex)
	if !ok || duplex.disabled || duplex.protocol != usagetap.Responses {
		return nil, false
	}
	tap, ok := duplex.tap.(*usagetap.WebSocket)
	if ok {
		duplex.allowMessage = allowMessage
	}
	return tap, ok
}

type usageObserverDuplex struct {
	*usageObserverBody
	writer       io.Writer
	allowMessage func() bool
}

func (b *usageObserverDuplex) Write(p []byte) (int, error) {
	// Feed before forwarding, so a fast provider cannot reply before the
	// request's metadata is visible to the concurrent reader. No I/O under mu.
	if b.observeClientWrite(p, false) && b.allowMessage != nil && !b.allowMessage() {
		return 0, net.ErrClosed
	}
	n, err := b.writer.Write(p)
	if err != nil || n != len(p) {
		b.observeClientWrite(nil, true)
	}
	return n, err
}

func (b *usageObserverDuplex) observeClientWrite(p []byte, failed bool) (startsMessage bool) {
	startsMessage = true // Fail closed if observation is unavailable.
	b.mu.Lock()
	defer b.mu.Unlock()
	tap, ok := b.tap.(*usagetap.WebSocket)
	if !ok || b.closed || b.disabled {
		return
	}
	defer func() {
		if recover() != nil {
			tap.LoseClientRequests()
		}
	}()
	if failed {
		tap.LoseClientRequests()
		return true
	}
	return tap.FeedClient(p)
}
