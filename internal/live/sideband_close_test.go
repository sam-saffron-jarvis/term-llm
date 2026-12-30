package live

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestSidebandCloseDuringRedial(t *testing.T) {
	dialers := []struct {
		name string
		dial func(t *testing.T, url string) (closeFn func(), done <-chan struct{})
	}{
		{"openai", func(t *testing.T, url string) (func(), <-chan struct{}) {
			s, err := dialOpenAISideband(context.Background(), openAISidebandConfig{
				BaseURL: url + "/v1", CallID: "call", APIKey: "key", InitialBackoff: time.Millisecond,
			})
			must.NoErr(t, err)
			return s.Close, s.done
		}},
		{"chatgpt", func(t *testing.T, url string) (func(), <-chan struct{}) {
			s, err := dialSideband(context.Background(), sidebandConfig{
				BaseURL: "ws" + strings.TrimPrefix(url, "http"), CallID: "call", InitialBackoff: time.Millisecond,
			})
			must.NoErr(t, err)
			return s.Close, s.done
		}},
	}

	for _, tc := range dialers {
		t.Run(tc.name, func(t *testing.T) {
			dropFirst := make(chan struct{})
			redialArrived := make(chan struct{})
			acceptRedial := make(chan struct{})
			redialClosed := make(chan struct{})
			testDone := make(chan struct{})
			var dropOnce, acceptOnce sync.Once
			releaseDrop := func() { dropOnce.Do(func() { close(dropFirst) }) }
			releaseAccept := func() { acceptOnce.Do(func() { close(acceptRedial) }) }

			var dials atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt := dials.Add(1)
				if attempt == 2 {
					close(redialArrived)
					select {
					case <-acceptRedial:
					case <-testDone:
						return
					}
				}
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					if attempt == 2 {
						close(redialClosed)
					}
					return
				}
				defer conn.Close()
				if attempt == 1 {
					select {
					case <-dropFirst:
					case <-testDone:
					}
					return
				}
				go func() {
					<-testDone
					_ = conn.Close()
				}()
				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						if attempt == 2 {
							close(redialClosed)
						}
						return
					}
				}
			}))

			closeFn, done := tc.dial(t, server.URL)
			closed := make(chan struct{})
			var closeStartOnce sync.Once
			startClose := func() {
				closeStartOnce.Do(func() {
					go func() {
						closeFn()
						close(closed)
					}()
				})
			}
			t.Cleanup(func() {
				close(testDone)
				releaseDrop()
				releaseAccept()
				startClose()
				<-closed
				server.Close()
			})

			timeout := time.After(3 * time.Second)
			releaseDrop()
			select {
			case <-redialArrived:
			case <-timeout:
				t.Fatal("redial did not arrive")
			}

			startClose()
			select {
			case <-done:
			case <-timeout:
				t.Fatal("sideband did not signal stop")
			}
			releaseAccept()

			select {
			case <-closed:
			case <-timeout:
				t.Fatal("Close blocked during redial")
			}
			select {
			case <-redialClosed:
			case <-timeout:
				t.Fatal("redialed connection still open after Close")
			}
		})
	}
}

func TestSidebandSetConnRejectedAfterStop(t *testing.T) {
	var dummy websocket.Conn
	oa := &openAISideband{ready: make(chan struct{}), done: make(chan struct{}), finished: make(chan struct{})}
	oa.markStopped()
	if oa.setConn(&dummy) || oa.conn != nil {
		t.Fatal("openAISideband.setConn accepted conn after stop")
	}
	cg := &sideband{ready: make(chan struct{}), done: make(chan struct{}), finished: make(chan struct{})}
	cg.markStopped()
	if cg.setConn(&dummy) || cg.conn != nil {
		t.Fatal("sideband.setConn accepted conn after stop")
	}
}
