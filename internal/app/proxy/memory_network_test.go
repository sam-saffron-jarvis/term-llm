package proxy

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// testDial connects to one test server, whatever the address.
type testDial = func(ctx context.Context, network, addr string) (net.Conn, error)

// testNetwork puts a server that hasn't started on a network.
type testNetwork func(*httptest.Server) testDial

func overTCP(server *httptest.Server) testDial {
	addr := server.Listener.Addr().String()
	return func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, addr)
	}
}

// inMemory uses connections that virtual time can wait for.
func inMemory(server *httptest.Server) testDial {
	_ = server.Listener.Close()
	listener := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	server.Listener = listener
	return listener.dial
}

// startInMemory runs the proxy and its upstream, and returns how to dial the proxy.
func startInMemory(t *testing.T, s *Service, upstream http.HandlerFunc) testDial {
	t.Helper()
	up, front := httptest.NewUnstartedServer(upstream), httptest.NewUnstartedServer(s)
	s.transport.DialContext = inMemory(up)
	dial := inMemory(front)
	for _, server := range []*httptest.Server{up, front} {
		server.Start()
		t.Cleanup(server.Close)
	}
	return dial
}

type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return newReadAheadConn(client), nil
	case <-l.done:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9} }

// readAheadConn buffers a little of what it receives, as a socket would. Without
// that, TLS deadlocks when both ends write.
type readAheadConn struct {
	net.Conn
	chunks chan []byte
	rest   []byte
	closed chan struct{}
	once   sync.Once
}

func newReadAheadConn(conn net.Conn) *readAheadConn {
	c := &readAheadConn{Conn: conn, chunks: make(chan []byte, 8), closed: make(chan struct{})}
	go func() {
		defer close(c.chunks)
		for {
			p := make([]byte, 32<<10)
			n, err := conn.Read(p)
			if n > 0 {
				select {
				case c.chunks <- p[:n]:
				case <-c.closed:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	return c
}

func (c *readAheadConn) Read(p []byte) (int, error) {
	if len(c.rest) == 0 {
		chunk, ok := <-c.chunks
		if !ok {
			return 0, io.EOF
		}
		c.rest = chunk
	}
	n := copy(p, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}

func (c *readAheadConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}
