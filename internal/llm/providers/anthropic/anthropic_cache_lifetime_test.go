package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestCacheLifetimeOnTheWire(t *testing.T) {
	var body string
	start := `{"input_tokens":1,"cache_creation_input_tokens":50,"cache_creation":{"ephemeral_5m_input_tokens":20,"ephemeral_1h_input_tokens":30}}`
	delta := `{"output_tokens":2}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"type":"message_start","message":{"usage":`+start+"}}\n\n")
		fmt.Fprint(w, `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":`+delta+"}\n\n")
		fmt.Fprint(w, `data: {"type":"message_stop"}`+"\n\n")
	}))
	defer server.Close()
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	// Only Anthropic's own API gets a longer lifetime, so keep its URL.
	client, err := newAnthropicClient("test-key", anthropicDefaultBaseURL, &http.Client{Transport: goldenRedirectTransport{target, http.DefaultTransport}})
	if err != nil {
		t.Fatal(err)
	}
	provider := &AnthropicProvider{client: client, model: "claude-opus-5-6"}
	if !provider.Capabilities().ExtendedPromptCache {
		t.Fatal("first-party provider doesn't offer a 1-hour cache")
	}

	calls := 0
	ctx := core.WithPromptCacheLifetime(t.Context(), "chat", func(context.Context) bool { calls++; return true }, nil)
	send := func(ctx context.Context, sessionID string) core.Usage {
		t.Helper()
		stream, err := provider.Stream(ctx, core.Request{
			SessionID: sessionID,
			Messages: []core.Message{
				core.SystemText("Be brief."),
				core.UserText("first"),
				{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "t1", Name: "read", Arguments: json.RawMessage(`{}`)}}}},
				core.ToolResultMessage("t1", "read", "result", nil),
			},
			Tools: []core.ToolSpec{{Name: "read", Schema: map[string]any{"type": "object"}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		var usage core.Usage
		for {
			event, err := stream.Recv()
			if err == io.EOF {
				return usage
			}
			if err != nil {
				t.Fatal(err)
			}
			if event.Use != nil {
				usage.Add(*event.Use)
			}
		}
	}

	usage := send(ctx, "chat")
	breakpoints := strings.Count(body, `"cache_control"`)
	if breakpoints < 3 || strings.Count(body, `"ttl":"1h"`) != breakpoints || calls != 1 {
		t.Fatalf("extended request: %d breakpoints, %d calls\n%s", breakpoints, calls, body)
	}
	if usage.CacheWriteTokens != 50 || usage.CacheWrite1hTokens != 30 {
		t.Fatalf("usage = %+v", usage)
	}

	// A native search makes several model calls. The final totals cover them
	// all, but only the prompt's own writes get the 1-hour lifetime.
	start = `{"input_tokens":4,"cache_creation_input_tokens":10793,"cache_creation":{"ephemeral_1h_input_tokens":10793}}`
	delta = `{"input_tokens":6,"cache_creation_input_tokens":26217,"cache_read_input_tokens":10793,"output_tokens":508,"server_tool_use":{"web_search_requests":2}}`
	if usage := send(ctx, "chat"); usage.CacheWriteTokens != 26217 || usage.CacheWrite1hTokens != 10793 {
		t.Fatalf("search with a 1-hour prompt = %+v", usage)
	}

	gateway := newAnthropicTestProvider(t, server.URL, "claude-opus-5-6")
	if gateway.Capabilities().ExtendedPromptCache {
		t.Fatal("a custom gateway offered a 1-hour cache")
	}

	// Sub-agents inherit the context but not the session.
	for name, ctx := range map[string]context.Context{"sub-agent": ctx, "unbound": t.Context()} {
		if send(ctx, "child"); strings.Contains(body, `"ttl"`) || !strings.Contains(body, `"cache_control"`) {
			t.Fatalf("%s request changed the cache lifetime:\n%s", name, body)
		}
	}
}
