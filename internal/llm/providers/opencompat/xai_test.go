package opencompat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestXAIStreamStandard_AllowsLargeSSEDataLines(t *testing.T) {
	origClient := defaultHTTPClient
	defer func() {
		defaultHTTPClient = origClient
	}()

	largeText := strings.Repeat("a", 1024*1024+1024)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Fatalf("unexpected path %q", r.URL.Path)
		}

		chunk, err := json.Marshal(oaiChatResponse{
			Choices: []oaiChoice{{
				Delta: &oaiMessage{Content: largeText},
			}},
		})
		must.NoErr(t, err, "marshal chunk")

		w.Header().Set("Content-Type", "text/event-stream")
		must.NoErr(t, must.ErrOf(w.Write([]byte("data: "))), "write prefix")
		must.NoErr(t, must.ErrOf(w.Write(chunk)), "write chunk")
		must.NoErr(t, must.ErrOf(w.Write([]byte("\n\ndata: [DONE]\n\n"))), "write done")
	}))
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	must.NoErr(t, err, "parse server URL")

	defaultHTTPClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			cloned := req.Clone(req.Context())
			urlCopy := *req.URL
			cloned.URL = &urlCopy
			cloned.URL.Scheme = serverURL.Scheme
			cloned.URL.Host = serverURL.Host
			return server.Client().Transport.RoundTrip(cloned)
		}),
	}

	provider := NewXAIProvider("test-key", "test-model")
	stream, err := provider.Stream(context.Background(), Request{
		Messages: []Message{UserText("hello")},
	})
	must.NoErr(t, err, "stream")
	defer stream.Close()

	var got strings.Builder
	var sawDone bool
	for {
		event, err := stream.Recv()
		if err == io.EOF {
			break
		}
		must.NoErr(t, err, "recv")
		switch event.Type {
		case EventTextDelta:
			got.WriteString(event.Text)
		case EventDone:
			sawDone = true
		case EventError:
			t.Fatalf("unexpected stream error: %v", event.Err)
		}
	}

	if got.String() != largeText {
		t.Fatalf("expected %d bytes of streamed text, got %d", len(largeText), got.Len())
	}
	if !sawDone {
		t.Fatal("expected EventDone")
	}
}

func TestXAIStreamStandard_SuppressesReasoningWhitespaceAfterBufferedTag(t *testing.T) {
	origClient := defaultHTTPClient
	defer func() {
		defaultHTTPClient = origClient
	}()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w,
			"data: {\"choices\":[{\"delta\":{\"content\":\"<has_function_call>\"}}]}\n\n"+
				"data: {\"choices\":[{\"delta\":{\"content\":\"\\n\\n\",\"reasoning_content\":\"thinking\"}}]}\n\n"+
				"data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"+
				"data: [DONE]\n\n",
		)
	}))
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	must.NoErr(t, err, "parse server URL")
	defaultHTTPClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			cloned := req.Clone(req.Context())
			urlCopy := *req.URL
			cloned.URL = &urlCopy
			cloned.URL.Scheme = serverURL.Scheme
			cloned.URL.Host = serverURL.Host
			return server.Client().Transport.RoundTrip(cloned)
		}),
	}

	provider := NewXAIProvider("test-key", "test-model")
	stream, err := provider.Stream(context.Background(), Request{Messages: []Message{UserText("hello")}})
	must.NoErr(t, err, "stream")
	defer stream.Close()

	var gotText, gotReasoning strings.Builder
	for {
		event, err := stream.Recv()
		if err == io.EOF {
			break
		}
		must.NoErr(t, err, "recv")
		switch event.Type {
		case EventTextDelta:
			gotText.WriteString(event.Text)
		case EventReasoningDelta:
			gotReasoning.WriteString(event.Text)
		case EventError:
			t.Fatalf("unexpected stream error: %v", event.Err)
		}
	}

	if gotText.String() != "hello" {
		t.Fatalf("text = %q, want tag stripped and reasoning whitespace artifact suppressed", gotText.String())
	}
	if gotReasoning.String() != "thinking" {
		t.Fatalf("reasoning = %q, want preserved reasoning", gotReasoning.String())
	}
}

func TestXAIStreamWithSearch_AllowsLargeSSEDataLines(t *testing.T) {
	origClient := defaultHTTPClient
	defer func() {
		defaultHTTPClient = origClient
	}()

	largeText := strings.Repeat("b", 1024*1024+1024)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Fatalf("unexpected path %q", r.URL.Path)
		}

		delta, err := json.Marshal(xaiResponsesEvent{
			Type:  "response.output_text.delta",
			Delta: largeText,
		})
		must.NoErr(t, err, "marshal delta")

		completed, err := json.Marshal(xaiResponsesEvent{
			Type: "response.completed",
			Response: &xaiResponsesCompletion{
				Usage: &xaiResponsesUsage{InputTokens: 10, OutputTokens: 20},
			},
		})
		must.NoErr(t, err, "marshal completed")

		w.Header().Set("Content-Type", "text/event-stream")
		must.NoErr(t, must.ErrOf(w.Write([]byte("data: "))), "write prefix")
		must.NoErr(t, must.ErrOf(w.Write(delta)), "write delta")
		must.NoErr(t, must.ErrOf(w.Write([]byte("\n\ndata: "))), "write separator")
		must.NoErr(t, must.ErrOf(w.Write(completed)), "write completed")
		must.NoErr(t, must.ErrOf(w.Write([]byte("\n\ndata: [DONE]\n\n"))), "write done")
	}))
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	must.NoErr(t, err, "parse server URL")

	defaultHTTPClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			cloned := req.Clone(req.Context())
			urlCopy := *req.URL
			cloned.URL = &urlCopy
			cloned.URL.Scheme = serverURL.Scheme
			cloned.URL.Host = serverURL.Host
			return server.Client().Transport.RoundTrip(cloned)
		}),
	}

	provider := NewXAIProvider("test-key", "test-model")
	stream, err := provider.Stream(context.Background(), Request{
		Messages: []Message{UserText("hello")},
		Search:   true,
	})
	must.NoErr(t, err, "stream")
	defer stream.Close()

	var got strings.Builder
	var gotUsage *Usage
	var sawDone bool
	for {
		event, err := stream.Recv()
		if err == io.EOF {
			break
		}
		must.NoErr(t, err, "recv")
		switch event.Type {
		case EventTextDelta:
			got.WriteString(event.Text)
		case EventUsage:
			gotUsage = event.Use
		case EventDone:
			sawDone = true
		case EventError:
			t.Fatalf("unexpected stream error: %v", event.Err)
		}
	}

	if got.String() != largeText {
		t.Fatalf("expected %d bytes of streamed text, got %d", len(largeText), got.Len())
	}
	if gotUsage == nil || gotUsage.InputTokens != 10 || gotUsage.OutputTokens != 20 {
		t.Fatalf("unexpected usage: %+v", gotUsage)
	}
	if !sawDone {
		t.Fatal("expected EventDone")
	}
}

func TestXAIProviderStreamSendsExplicitParallelToolCallsFalse(t *testing.T) {
	origClient := defaultHTTPClient
	defer func() {
		defaultHTTPClient = origClient
	}()

	var got struct {
		ParallelToolCalls *bool             `json:"parallel_tool_calls,omitempty"`
		Tools             []json.RawMessage `json:"tools,omitempty"`
		Stream            bool              `json:"stream"`
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
		must.NoErr(t, json.NewDecoder(r.Body).Decode(&got), "decode request")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	must.NoErr(t, err, "parse server URL")

	defaultHTTPClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			cloned := req.Clone(req.Context())
			urlCopy := *req.URL
			cloned.URL = &urlCopy
			cloned.URL.Scheme = serverURL.Scheme
			cloned.URL.Host = serverURL.Host
			return server.Client().Transport.RoundTrip(cloned)
		}),
	}

	provider := NewXAIProvider("test-key", "test-model")
	stream, err := provider.Stream(context.Background(), Request{
		Messages: []Message{UserText("hello")},
		Tools: []ToolSpec{{
			Name:        "echo",
			Description: "Echo input",
			Schema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"text": map[string]interface{}{"type": "string"},
				},
			},
		}},
		ParallelToolCalls: false,
	})
	must.NoErr(t, err, "Stream() error")
	defer stream.Close()

	drainStreamToDone(t, stream)

	if got.ParallelToolCalls == nil {
		t.Fatal("expected parallel_tool_calls to be sent explicitly")
	}
	if *got.ParallelToolCalls {
		t.Fatalf("expected parallel_tool_calls=false, got %v", *got.ParallelToolCalls)
	}
	if len(got.Tools) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(got.Tools))
	}
	if !got.Stream {
		t.Fatal("expected stream=true")
	}
}

func TestXAIStream_FinishReasonLengthWithToolCallsReturnsOutputLimitError(t *testing.T) {
	origClient := defaultHTTPClient
	defer func() { defaultHTTPClient = origClient }()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// Tool call chunk followed by finish_reason "length"
		_, _ = io.WriteString(w,
			"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-1\",\"type\":\"function\",\"function\":{\"name\":\"shell\",\"arguments\":\"{\\\"cmd\\\":\\\"ls\"}}]}}]}\n\n"+
				"data: {\"choices\":[{\"finish_reason\":\"length\"}]}\n\n"+
				"data: [DONE]\n\n",
		)
	}))
	defer server.Close()

	defaultHTTPClient = server.Client()
	parsedURL, _ := url.Parse(server.URL)
	provider := &XAIProvider{apiKey: "test-key", model: "grok-test"}
	// Override the xAI base URL by using a transport that redirects.
	defaultHTTPClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			req.URL.Host = parsedURL.Host
			req.URL.Scheme = parsedURL.Scheme
			return http.DefaultTransport.RoundTrip(req)
		}),
	}

	stream, err := provider.Stream(context.Background(), Request{
		Messages: []Message{UserText("hello")},
	})
	must.NoErr(t, err, "stream")
	defer stream.Close()

	var sawToolCall, sawError bool
	for {
		event, err := stream.Recv()
		if err == io.EOF {
			break
		}
		must.NoErr(t, err, "recv")
		switch event.Type {
		case EventToolCall:
			sawToolCall = true
		case EventError:
			sawError = true
			var outputErr *OutputLimitError
			if !errors.As(event.Err, &outputErr) {
				t.Fatalf("expected OutputLimitError, got %T: %v", event.Err, event.Err)
			}
		}
	}
	if sawToolCall {
		t.Fatal("tool call should not be emitted when finish_reason is length")
	}
	if !sawError {
		t.Fatal("expected OutputLimitError")
	}
}

func TestXAIProviderStreamSendsExplicitZeroTemperatureAndTopP(t *testing.T) {
	origClient := defaultHTTPClient
	defer func() {
		defaultHTTPClient = origClient
	}()

	var got struct {
		Temperature *float64 `json:"temperature,omitempty"`
		TopP        *float64 `json:"top_p,omitempty"`
		Stream      bool     `json:"stream"`
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
		must.NoErr(t, json.NewDecoder(r.Body).Decode(&got), "decode request")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	must.NoErr(t, err, "parse server URL")

	defaultHTTPClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			cloned := req.Clone(req.Context())
			urlCopy := *req.URL
			cloned.URL = &urlCopy
			cloned.URL.Scheme = serverURL.Scheme
			cloned.URL.Host = serverURL.Host
			return server.Client().Transport.RoundTrip(cloned)
		}),
	}

	provider := NewXAIProvider("test-key", "test-model")
	stream, err := provider.Stream(context.Background(), Request{
		Messages:       []Message{UserText("hello")},
		Temperature:    0,
		TemperatureSet: true,
		TopP:           0,
		TopPSet:        true,
	})
	must.NoErr(t, err, "Stream() error")
	defer stream.Close()

	drainStreamToDone(t, stream)

	if got.Temperature == nil {
		t.Fatal("expected temperature=0 to be sent explicitly")
	}
	if *got.Temperature != 0 {
		t.Fatalf("expected temperature=0, got %v", *got.Temperature)
	}
	if got.TopP == nil {
		t.Fatal("expected top_p=0 to be sent explicitly")
	}
	if *got.TopP != 0 {
		t.Fatalf("expected top_p=0, got %v", *got.TopP)
	}
	if !got.Stream {
		t.Fatal("expected stream=true")
	}
}
