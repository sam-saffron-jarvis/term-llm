package proxy

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

const lifetimeEvent = "data: {}\n\n"

// sendEvents streams count events, one after every pause.
func sendEvents(w http.ResponseWriter, count int, pause time.Duration) {
	w.Header().Set("Content-Type", "text/event-stream")
	for range count {
		time.Sleep(pause)
		if _, err := io.WriteString(w, lifetimeEvent); err != nil {
			return
		}
		_ = http.NewResponseController(w).Flush()
	}
}

// lifetimeRequest sends a request through the proxy to an upstream in memory.
func lifetimeRequest(t *testing.T, upstream http.HandlerFunc) (*Service, *http.Response) {
	t.Helper()
	s := testService(t)
	r := route("http", "/local/", "http://127.0.0.1:9", "X-Local", "key")
	r.Usage = "auto"
	configure(t, s, Config{Routes: []Route{r}}, map[string]material{"key": boundMaterial(t, r.Upstream, "trusted")})
	transport := &http.Transport{DialContext: startInMemory(t, s, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // Only then does a server notice that its client left.
		upstream(w, r)
	})}
	t.Cleanup(transport.CloseIdleConnections)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://local/local/responses", strings.NewReader(`{}`))
	must.NoErr(t, err)
	req.Header.Set("X-Local", "Local "+caller(t, s, "http"))
	resp, err := transport.RoundTrip(req)
	must.NoErr(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return s, resp
}

func TestResponseOutlastsRequestTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		s, resp := lifetimeRequest(t, func(w http.ResponseWriter, r *http.Request) {
			sendEvents(w, 12, 10*time.Minute)
			<-r.Context().Done() // It never says that it's done.
		})
		body, err := io.ReadAll(resp.Body)
		if err == nil || string(body) != strings.Repeat(lifetimeEvent, 12) {
			t.Errorf("received %d bytes, then %v", len(body), err)
		}
		if age := time.Since(started); age != 2*time.Hour+15*time.Minute {
			t.Errorf("cut off after %v, want 15 minutes after the last event", age)
		}
		synctest.Wait()
		if len(s.slots) != 0 {
			t.Error("slot still in use")
		}
		records, _, err := s.store.records(nil, 50)
		if err != nil || len(records) != 1 || records[0].Outcome != "canceled_or_timeout" || records[0].Received != int64(len(body)) {
			t.Errorf("records = %+v, %v", records, err)
		}
	})
}

func TestResponseHasToStartWithinRequestTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		_, resp := lifetimeRequest(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
		if age := time.Since(started); resp.StatusCode != http.StatusBadGateway || age != 15*time.Minute {
			t.Errorf("status %d after %v", resp.StatusCode, age)
		}
	})
}

func TestClientThatStopsReadingReleasesSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := lifetimeRequest(t, func(w http.ResponseWriter, _ *http.Request) { sendEvents(w, 1000, time.Second) })
		time.Sleep(14 * time.Minute)
		if len(s.slots) != 1 {
			t.Fatal("gave up on the client too soon")
		}
		time.Sleep(2 * time.Minute)
		if len(s.slots) != 0 {
			t.Error("slot still in use")
		}
	})
}

// tunnelCall sends a request through a native tunnel and reads its response.
func tunnelCall(f *claudeForwardFixture, conn io.Writer, reader *bufio.Reader) (resp *http.Response, body []byte, err error) {
	const request = `{"model":"fixture"}`
	if _, err := fmt.Fprintf(conn, "POST /v1/messages HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s", claudeAPIHost, f.access, len(request), request); err != nil {
		return nil, nil, err
	}
	if resp, err = http.ReadResponse(reader, nil); err != nil {
		return nil, nil, err
	}
	body, err = io.ReadAll(resp.Body)
	return resp, body, err
}

func TestNativeTunnelClosesBetweenRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newClaudeForwardFixtureOn(t, inMemory, 1, []string{"POST /v1/messages"})
		var events int
		f.api = func(w http.ResponseWriter, _ *http.Request) { sendEvents(w, events, 10*time.Minute) }
		conn, reader := f.native(t)
		_ = conn.SetDeadline(time.Time{})
		opened := time.Now()
		for _, step := range []struct {
			name   string
			events int
			closes bool
		}{
			{"new", 1, false},
			{"outlasts the hour", 12, false},
			{"old", 3, true},
		} {
			events = step.events
			resp, body, err := tunnelCall(f, conn, reader)
			if err != nil || string(body) != strings.Repeat(lifetimeEvent, step.events) {
				t.Fatalf("%s: %d bytes, %v, %v after opening", step.name, len(body), err, time.Since(opened))
			}
			if resp.Close != step.closes {
				t.Errorf("%s: closes = %t", step.name, resp.Close)
			}
		}
		if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
			t.Errorf("after the last response: %v", err)
		}
		f.service.socketWG.Wait()
	})
}

func TestNativeTunnelWithoutReaderCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newClaudeForwardFixtureOn(t, inMemory, 1, []string{"POST /v1/messages"})
		f.api = func(w http.ResponseWriter, _ *http.Request) { sendEvents(w, 1000, time.Second) }
		conn, _ := f.native(t)
		_ = conn.SetDeadline(time.Time{})
		opened := time.Now()
		must.NoErr(t, must.ErrOf(fmt.Fprintf(conn, "POST /v1/messages HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Length: 2\r\n\r\n{}", claudeAPIHost, f.access)))
		f.service.socketWG.Wait()
		if age := time.Since(opened); age < 15*time.Minute || age > 16*time.Minute {
			t.Errorf("closed after %v", age)
		}
	})
}
