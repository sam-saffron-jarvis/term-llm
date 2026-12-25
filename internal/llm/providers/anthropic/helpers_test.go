package anthropic

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	llmstream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/providerhttp"
)

const summaryPrefix = "[Context Compaction]\n"

// isRetryable mirrors the structured part of the root llm retry classifier
// (incomplete streams and HTTP status errors), which this package cannot
// import. String heuristics are covered by internal/llm/retry_test.go.
func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	var incomplete *llmstream.StreamIncompleteError
	if errors.As(err, &incomplete) {
		return true
	}
	var statusErr interface{ HTTPStatusCode() int }
	if errors.As(err, &statusErr) {
		return providerhttp.RetryableStatus(statusErr.HTTPStatusCode())
	}
	return false
}

// goldenAssistantFromEvents rebuilds the assistant turn the engine would
// replay: reasoning (with signature), text, and tool calls.
func goldenAssistantFromEvents(events []core.Event) (core.Message, []core.ToolCall) {
	var reasoning, text strings.Builder
	var encrypted string
	var calls []core.ToolCall
	for _, ev := range events {
		switch ev.Type {
		case core.EventReasoningDelta:
			reasoning.WriteString(ev.Text)
			// Like the engine, the last encrypted payload of a turn wins.
			if ev.ReasoningEncryptedContent != "" {
				encrypted = ev.ReasoningEncryptedContent
			}
		case core.EventTextDelta:
			text.WriteString(ev.Text)
		case core.EventToolCall:
			if ev.Tool != nil {
				calls = append(calls, *ev.Tool)
			}
		}
	}
	msg := core.Message{Role: core.RoleAssistant}
	if encrypted != "" || reasoning.Len() > 0 || text.Len() > 0 {
		msg.Parts = append(msg.Parts, core.Part{
			Type:                      core.PartText,
			Text:                      text.String(),
			ReasoningContent:          reasoning.String(),
			ReasoningEncryptedContent: encrypted,
		})
	}
	for i := range calls {
		call := calls[i]
		msg.Parts = append(msg.Parts, core.Part{Type: core.PartToolCall, ToolCall: &call})
	}
	return msg, calls
}

func drainGoldenStream(t *testing.T, stream core.Stream) []core.Event {
	t.Helper()
	defer stream.Close()
	var events []core.Event
	for {
		ev, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return events
		}
		if err != nil {
			events = append(events, core.Event{Type: core.EventError, Err: err})
			return events
		}
		events = append(events, ev)
		if ev.Type == core.EventDone {
			return events
		}
	}
}

// goldenRedirectTransport sends every request to the fixture server while
// preserving the original path, raw path, query, and headers.
type goldenRedirectTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (rt goldenRedirectTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	clone.URL.Scheme = rt.target.Scheme
	clone.URL.Host = rt.target.Host
	clone.Host = rt.target.Host
	return rt.base.RoundTrip(clone)
}

func equalSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func newOpenCodeGoAnthropicProvider(apiKey, baseURL, model string, client *http.Client) *AnthropicProvider {
	return NewMessagesProvider(apiKey, baseURL, model, client, "invalid OpenCode Go base URL")
}

func buildAnthropicMessages(messages []core.Message) (string, []anthropicMessage) {
	return buildAnthropicMessagesWithTools(messages, nil)
}

func TestMain(m *testing.M) {
	// The real hooks live in the root llm package (model registry); a minimal
	// stand-in strips explicit effort suffixes so suffix decoding is covered.
	ParentHooks.BaseModelAndEffort = func(model string) (string, string) {
		if base, ok := trimKnownEffortSuffix(model); ok && !(base == "claude-sonnet-4-6" && strings.HasSuffix(model, "-xhigh")) {
			return base, model[len(base)+1:]
		}
		return model, ""
	}
	os.Exit(m.Run())
}
