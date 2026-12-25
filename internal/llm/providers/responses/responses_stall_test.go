package responses

import (
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

// A stall ends a response like a closed connection does: the calls that were
// complete still count.
func TestStalledHTTPResponseKeepsCompleteToolCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body, upstream := io.Pipe()
		go io.WriteString(upstream, `data: {"type":"response.created","response":{"id":"r1"}}

data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{}"}}

`)
		client := &ResponsesClient{BaseURL: "https://example.test/v1/responses", HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body}, nil
		})}}
		started := time.Now()
		stream, err := client.Stream(t.Context(), ResponsesRequest{Model: "gpt-test", Stream: true, Input: []ResponsesInputItem{{Type: "message", Role: "user", Content: "hi"}}}, false)
		must.NoErr(t, err)
		defer stream.Close()
		var calls []string
		for {
			event, err := stream.Recv()
			must.NoErr(t, err, "stream ended without an error event")
			if event.Type == EventToolCall {
				calls = append(calls, event.Tool.Name)
			}
			if event.Type != EventError {
				continue
			}
			var incomplete *StreamIncompleteError
			const want = "Responses API SSE closed before response.completed or [DONE]: nothing received for 5m0s"
			if !errors.As(event.Err, &incomplete) || event.Err.Error() != want {
				t.Errorf("error = %v, want %s", event.Err, want)
			}
			break
		}
		if waited := time.Since(started); waited != 5*time.Minute || len(calls) != 1 || calls[0] != "read_file" {
			t.Errorf("calls %q after %v", calls, waited)
		}
	})
}
