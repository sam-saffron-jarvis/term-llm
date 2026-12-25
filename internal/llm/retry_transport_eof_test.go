package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/providers/opencompat"
	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestIsRetryable_TransportEOF(t *testing.T) {
	postURL := "https://example.test/v1/chat/completions"
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"post io.EOF", fmt.Errorf("API request failed: %w", &url.Error{Op: "Post", URL: postURL, Err: io.EOF}), true},
		{"post io.ErrUnexpectedEOF", fmt.Errorf("API request failed: %w", &url.Error{Op: "Post", URL: postURL, Err: io.ErrUnexpectedEOF}), true},
		{"post wrapped net EOF", fmt.Errorf("API request failed: %w", &url.Error{Op: "Post", URL: postURL, Err: &net.OpError{Op: "read", Net: "tcp", Err: io.EOF}}), true},
		{"bare io.EOF", io.EOF, false},
		{"bare io.ErrUnexpectedEOF", io.ErrUnexpectedEOF, false},
		{"non-transport wrapped EOF", fmt.Errorf("stream closed: %w", io.EOF), false},
		{"non-transport JSON unexpected EOF", fmt.Errorf("invalid JSON chunk: %w", io.ErrUnexpectedEOF), false},
		{"url parse EOF", &url.Error{Op: "parse", URL: "://bad", Err: io.EOF}, false},
		{"unrelated joined EOF", errors.Join(&url.Error{Op: "Post", URL: postURL, Err: errors.New("x509")}, io.EOF), false},
		{"replay unsafe transport EOF", &corestream.ReplayUnsafeError{Err: fmt.Errorf("API request failed: %w", &url.Error{Op: "Post", URL: postURL, Err: io.EOF})}, false},
		{"canceled transport EOF", fmt.Errorf("API request failed: %w", &url.Error{Op: "Post", URL: postURL, Err: errors.Join(context.Canceled, io.EOF)}), false},
		{"http 400 mentioning EOF", providerhttp.NewStatusErrorString("Test", http.StatusBadRequest, "400 Bad Request", nil, "unexpected EOF"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRetryable(tc.err); got != tc.want {
				t.Fatalf("isRetryable(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestRetryProvider_OpenAICompatTransportEOF(t *testing.T) {
	hijackClose := func(t *testing.T, w http.ResponseWriter, raw string) {
		t.Helper()
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("ResponseWriter %T does not implement http.Hijacker", w)
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		if raw != "" {
			_, _ = buf.WriteString(raw)
			_ = buf.Flush()
		}
		_ = conn.Close()
	}

	for _, tc := range []struct {
		name      string
		rawPrefix string
	}{
		{name: "eof_before_headers", rawPrefix: ""},
		{name: "truncated_headers", rawPrefix: "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n"},
	} {
		t.Run(tc.name+"_after_tool", func(t *testing.T) {
			tool := &countingTool{}
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				switch requests.Add(1) {
				case 1:
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":%q,"arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n", tool.Spec().Name)
					_, _ = io.WriteString(w, "data: [DONE]\n\n")
				case 2:
					hijackClose(t, w, tc.rawPrefix)
				default:
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				}
			}))
			defer server.Close()

			registry := engine.NewToolRegistry()
			must.NoErr(t, registry.Register(tool))
			provider := WrapWithRetry(opencompat.NewOpenAICompatProvider(server.URL, "test-key", "test-model", "Test"), RetryConfig{
				MaxAttempts: 3, BaseBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond,
			})
			stream, err := engine.NewEngine(provider, registry).Stream(t.Context(), core.Request{
				Messages:   []core.Message{core.UserText("run tool")},
				Model:      "test-model",
				MaxTurns:   4,
				Tools:      []core.ToolSpec{tool.Spec()},
				ToolChoice: core.ToolChoice{Mode: core.ToolChoiceAuto},
			})
			must.NoErr(t, err)
			defer stream.Close()

			var text strings.Builder
			var retries int
			for {
				ev, err := stream.Recv()
				if err == io.EOF {
					break
				}
				must.NoErr(t, err)
				switch ev.Type {
				case core.EventTextDelta:
					text.WriteString(ev.Text)
				case core.EventRetry:
					retries++
				case core.EventError:
					t.Fatalf("unexpected error: %v", ev.Err)
				}
			}
			if requests.Load() != 3 || tool.calls.Load() != 1 || retries != 1 || text.String() != "done" {
				t.Fatalf("requests/tools/retries/text = %d/%d/%d/%q, want 3/1/1/done", requests.Load(), tool.calls.Load(), retries, text.String())
			}
		})
	}
}
