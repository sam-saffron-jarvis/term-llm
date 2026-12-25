package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/providers/anthropic"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// A refusal is an HTTP 200 with no content. It must surface as an error with
// the API's reason, once, with its usage.
func TestAnthropicRefusalIsReported(t *testing.T) {
	for _, tc := range []struct{ name, partial, details, want string }{
		{"with reason", "", `{"type":"refusal","category":"cyber","explanation":"Blocked; 503 overloaded is not retried."}`,
			"Claude refused this request (cyber): Blocked; 503 overloaded is not retried."},
		{"null details", "", `null`, "Claude refused this request: the provider gave no further reason"},
		{"after partial output", "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"Sure\"}}\n\n",
			`{"category":null,"explanation":null}`, "Claude refused this request: the provider gave no further reason"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7}}}\n\n"+tc.partial)
				fmt.Fprintf(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"refusal\",\"stop_details\":%s}}\n\n", tc.details)
				fmt.Fprint(w, "data: {\"type\":\"message_stop\"}\n\n")
			}))
			defer server.Close()
			provider, err := anthropic.NewAnthropicProviderWithOptions("key", "claude-opus-5-6", anthropic.AnthropicCredAPIKey, anthropic.AnthropicProviderOptions{BaseURL: server.URL})
			must.NoErr(t, err)
			stream, err := engine.NewEngine(WrapWithRetry(provider, DefaultRetryConfig()), nil).Stream(context.Background(), core.Request{Messages: []core.Message{core.UserText("hi")}})
			must.NoErr(t, err)
			defer stream.Close()
			var got error
			inputTokens := 0
			for {
				event, err := stream.Recv()
				if err == io.EOF {
					break
				}
				if err != nil {
					got = err
					break
				}
				switch {
				case event.Type == core.EventError:
					got = event.Err
				case event.Type == core.EventUsage && event.Use != nil:
					inputTokens += event.Use.InputTokens
				}
			}
			var refusal *core.RefusalError
			if !errors.As(got, &refusal) || got.Error() != tc.want {
				t.Fatalf("error = %v, want %q", got, tc.want)
			}
			if requests != 1 || inputTokens != 7 {
				t.Fatalf("requests = %d, input tokens = %d", requests, inputTokens)
			}
		})
	}
}
