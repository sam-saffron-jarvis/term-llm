package proxy

import (
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
)

// lifetimeSocket connects a client through the proxy to an upstream that runs
// respond for every message, one after another.
func lifetimeSocket(t *testing.T, usage string, respond func(up *websocket.Conn, request int)) (s *Service, client *websocket.Conn) {
	t.Helper()
	s = testService(t)
	r := route("ws", "/local/", "http://127.0.0.1:9", "X-Local", "key")
	r.WebSocket, r.Usage = true, usage
	configure(t, s, Config{Routes: []Route{r}}, map[string]material{"key": boundMaterial(t, r.Upstream, "trusted")})

	t.Cleanup(func() { time.Sleep(time.Minute) }) // Lets the upstream notice that it's over.
	dial := startInMemory(t, s, func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		requests := make(chan int, 10)
		go func() {
			defer close(requests)
			for request := 1; ; request++ {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
				requests <- request
			}
		}()
		for request := range requests {
			respond(conn, request)
		}
	})

	header := http.Header{"X-Local": {"Local " + caller(t, s, "ws")}}
	client, _, err := (&websocket.Dialer{NetDialContext: dial}).Dial("ws://local/local/responses", header)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return s, client
}

func sendEvent(conn *websocket.Conn, format string, args ...any) error {
	return conn.WriteMessage(websocket.TextMessage, fmt.Appendf(nil, format, args...))
}

// respondFor streams a response for some minutes. The rate limits that follow it
// aren't part of a response.
func respondFor(minutes int) func(up *websocket.Conn, request int) {
	return func(up *websocket.Conn, request int) {
		_ = sendEvent(up, `{"type":"response.created","response":{"id":"r%d"}}`, request)
		for range minutes {
			time.Sleep(time.Minute)
			if sendEvent(up, `{"type":"response.output_text.delta","delta":"x"}`) != nil {
				return
			}
		}
		_ = sendEvent(up, `{"type":"response.completed","response":{"id":"r%d","usage":{"input_tokens":1,"output_tokens":1}}}`, request)
		_ = sendEvent(up, `{"type":"codex.rate_limits"}`)
	}
}

// readResponse sends a request and reads events until its response completes.
func readResponse(client *websocket.Conn) error {
	if err := sendEvent(client, `{"type":"response.create"}`); err != nil {
		return err
	}
	return readUntil(client, "response.completed")
}

func readUntil(client *websocket.Conn, typ string) error {
	for {
		var event struct {
			Type string `json:"type"`
		}
		if err := client.ReadJSON(&event); err != nil {
			return err
		}
		if event.Type == typ {
			return nil
		}
	}
}

func TestWebSocketResponseOutlastsRequestTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, client := lifetimeSocket(t, "auto", respondFor(40))
		started := time.Now()
		if err := readResponse(client); err != nil {
			t.Fatalf("response cut off after %v: %v", time.Since(started), err)
		}
		if err := readUntil(client, "codex.rate_limits"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := client.ReadMessage(); err == nil {
			t.Fatal("unexpected message")
		}
		if age := time.Since(started); age != 45*time.Minute {
			t.Errorf("closed after %v", age)
		}
		synctest.Wait()
		if len(s.slots) != 0 {
			t.Error("slot still in use")
		}
	})
}

func TestWebSocketAnswersEveryRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, client := lifetimeSocket(t, "auto", respondFor(25))
		started := time.Now()
		for range 3 {
			if err := sendEvent(client, `{"type":"response.create"}`); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 3 {
			if err := readUntil(client, "response.completed"); err != nil {
				t.Fatalf("response %d cut off after %v: %v", i+1, time.Since(started), err)
			}
		}
		if _, _, err := client.ReadMessage(); err == nil {
			t.Fatal("unexpected message")
		}
		if age := time.Since(started); age != 75*time.Minute {
			t.Errorf("closed after %v", age)
		}
	})
}

func TestWebSocketRetiresBetweenResponses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const each, gap = 10 * time.Second, 20 * time.Millisecond
		s, client := lifetimeSocket(t, "auto", func(up *websocket.Conn, request int) {
			_ = sendEvent(up, `{"type":"response.created","response":{"id":"r%d"}}`, request)
			time.Sleep(each)
			_ = sendEvent(up, `{"type":"response.completed","response":{"id":"r%d","usage":{"input_tokens":1,"output_tokens":1}}}`, request)
		})
		started, responses := time.Now(), 0
		for {
			before := time.Now()
			if err := readResponse(client); err != nil {
				if cut := time.Since(before); cut != 0 {
					t.Errorf("response cut off after %v", cut)
				}
				break
			}
			responses++
			time.Sleep(gap)
		}
		if age := time.Since(started); age < 45*time.Minute || age > 45*time.Minute+each+gap {
			t.Errorf("retired after %v", age)
		}
		synctest.Wait()
		// Every response is on record, however many a connection carries.
		var recorded int
		if err := s.store.db.QueryRow("SELECT count(*) FROM requests WHERE outcome='complete'").Scan(&recorded); err != nil {
			t.Fatal(err)
		}
		if recorded != responses || responses < 200 {
			t.Errorf("recorded %d of %d responses", recorded, responses)
		}
	})
}

func TestWebSocketWithoutUsageClosesAfterAnHour(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, client := lifetimeSocket(t, "off", func(up *websocket.Conn, _ int) {
			for {
				time.Sleep(time.Minute)
				if up.WriteMessage(websocket.TextMessage, []byte("opaque")) != nil {
					return
				}
			}
		})
		started := time.Now()
		if err := readResponse(client); err == nil {
			t.Fatal("connection ended with a response")
		}
		for {
			if _, _, err := client.ReadMessage(); err != nil {
				break
			}
		}
		if age := time.Since(started); age != time.Hour {
			t.Errorf("closed after %v", age)
		}
		synctest.Wait()
		records, _, err := s.store.records(nil, 50)
		if err != nil || len(records) != 1 || records[0].Outcome != "lifetime_exceeded" {
			t.Errorf("records = %+v, %v", records, err)
		}
	})
}
