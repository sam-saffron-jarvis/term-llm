package responsesproviders

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestBuildResponsesInputWithInstructions_ExtractsSystem(t *testing.T) {
	t.Parallel()

	messages := []Message{
		{Role: RoleSystem, Parts: []Part{{Type: PartText, Text: "You are helpful."}}},
		{Role: RoleSystem, Parts: []Part{{Type: PartText, Text: "Be concise."}}},
		{Role: RoleUser, Parts: []Part{{Type: PartText, Text: "Hello"}}},
	}

	instructions, input := BuildResponsesInputWithInstructions(messages)

	if instructions != "You are helpful.\n\nBe concise." {
		t.Fatalf("expected joined system instructions, got %q", instructions)
	}

	// Should only have the user message, no developer-role items
	if len(input) != 1 {
		t.Fatalf("expected 1 input item (user message only), got %d", len(input))
	}
	if input[0].Role != "user" {
		t.Fatalf("expected user role, got %q", input[0].Role)
	}
}

func TestChatGPTHTTPClient_DoesNotUseClientTimeout(t *testing.T) {
	t.Parallel()

	if chatGPTHTTPClient.Timeout != 0 {
		t.Fatalf("expected no http.Client.Timeout for ChatGPT streaming client, got %s", chatGPTHTTPClient.Timeout)
	}
}

func TestNewChatGPTResponsesClientUsesTermLLMIdentity(t *testing.T) {
	t.Parallel()

	client := NewChatGPTResponsesClient(&credentials.ChatGPTCredentials{
		AccessToken: "test-token",
		AccountID:   "test-account",
	})
	if got := client.ExtraHeaders["OpenAI-Beta"]; got != "" {
		t.Fatalf("legacy OpenAI-Beta header = %q, want omitted", got)
	}
	if got := client.ExtraHeaders["originator"]; got != "term-llm" {
		t.Fatalf("originator = %q, want %q", got, chatGPTOriginator)
	}
	if got := client.ExtraHeaders["User-Agent"]; got != chatGPTUserAgent() {
		t.Fatalf("User-Agent = %q, want %q", got, chatGPTUserAgent())
	}
	if got := client.ExtraHeaders["version"]; got != "" {
		t.Fatalf("version = %q, want omitted (not a Codex application)", got)
	}
}

func TestChatGPTStream_RoutesInheritedKeyOnlyInSessionHeader(t *testing.T) {
	origClient := chatGPTHTTPClient
	defer func() { chatGPTHTTPClient = origClient }()

	var body []byte
	var sessionID string
	chatGPTHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		sessionID = req.Header.Get("session_id")
		var err error
		body, err = io.ReadAll(req.Body)
		must.NoErr(t, err, "read request")
		return &http.Response{
			StatusCode: http.StatusOK,
			Body: io.NopCloser(strings.NewReader(strings.Join([]string{
				`event: response.completed`,
				`data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
				`data: [DONE]`,
			}, "\n"))),
			Header: make(http.Header),
		}, nil
	})}

	provider := NewChatGPTProviderWithCreds(&credentials.ChatGPTCredentials{
		AccessToken: "test-token",
		AccountID:   "test-account",
		ExpiresAt:   time.Now().Add(time.Hour).Unix(),
	}, "gpt-5.6-sol-medium")

	stream, err := provider.Stream(context.Background(), Request{
		SessionID:      "chatgpt-session-123",
		CacheRoutingID: "chatgpt-parent-session",
		Messages:       []Message{UserText("hello")},
	})
	must.NoErr(t, err, "stream creation failed")
	defer stream.Close()
	drainStreamToDone(t, stream)

	if sessionID != "chatgpt-parent-session" {
		t.Fatalf("session_id header = %q, want %q", sessionID, "chatgpt-parent-session")
	}
	var payload map[string]any
	must.NoErr(t, json.Unmarshal(body, &payload), "decode request")
	if value, ok := payload["prompt_cache_key"]; ok {
		t.Fatalf("ChatGPT request contains prompt_cache_key = %#v", value)
	}
}

func TestChatGPTStream_CompactionAnchorDoesNotEmitPromptCacheBreakpoint(t *testing.T) {
	origClient := chatGPTHTTPClient
	defer func() { chatGPTHTTPClient = origClient }()

	var body []byte
	chatGPTHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var err error
		body, err = io.ReadAll(req.Body)
		must.NoErr(t, err, "read request")
		return &http.Response{
			StatusCode: http.StatusOK,
			Body: io.NopCloser(strings.NewReader(strings.Join([]string{
				`event: response.completed`,
				`data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
				`data: [DONE]`,
			}, "\n"))),
			Header: make(http.Header),
		}, nil
	})}

	provider := NewChatGPTProviderWithCreds(&credentials.ChatGPTCredentials{
		AccessToken: "test-token",
		AccountID:   "test-account",
		ExpiresAt:   time.Now().Add(time.Hour).Unix(),
	}, "gpt-5.6-sol-medium")
	messages := []Message{{
		Role:        RoleUser,
		CacheAnchor: true,
		Parts:       []Part{{Type: PartText, Text: "[Context Compaction]\nsummary"}},
	}}

	stream, err := provider.Stream(context.Background(), Request{Messages: messages})
	must.NoErr(t, err, "stream creation failed")
	defer stream.Close()
	drainStreamToDone(t, stream)

	if strings.Contains(string(body), "prompt_cache_breakpoint") {
		t.Fatalf("ChatGPT request contains unsupported prompt_cache_breakpoint: %s", body)
	}
	if !messages[0].CacheAnchor {
		t.Fatal("Stream mutated the caller's cache anchor")
	}
}

func TestChatGPTStream_ColdCatalogResolvesUltrafastSuffix(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	origClient := chatGPTHTTPClient
	t.Cleanup(func() { chatGPTHTTPClient = origClient })
	var catalogRequested bool
	var captured ResponsesRequest
	chatGPTHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body string
		switch {
		case strings.HasSuffix(req.URL.Path, "/models"):
			catalogRequested = true
			body = `{"models":[{"slug":"sol","supported_reasoning_levels":["high"],"service_tiers":[{"id":"ultrafast"}]}]}`
		case strings.HasSuffix(req.URL.Path, "/responses"):
			if err := json.NewDecoder(req.Body).Decode(&captured); err != nil {
				return nil, err
			}
			body = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n"
		default:
			return nil, fmt.Errorf("unexpected endpoint: %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	provider := NewChatGPTProviderWithCreds(&credentials.ChatGPTCredentials{
		AccessToken: "test-token", AccountID: "test-account", ExpiresAt: time.Now().Add(time.Hour).Unix(),
	}, "sol-high-ultrafast")
	stream, err := provider.Stream(t.Context(), Request{Messages: []Message{UserText("hello")}})
	must.NoErr(t, err)
	defer stream.Close()
	drainStreamToDone(t, stream)
	if !catalogRequested || captured.Model != "sol" || captured.ServiceTier != ServiceTierUltrafast || captured.Reasoning.Effort != "high" {
		t.Fatalf("catalog requested: %v; got %s/%s/%s", catalogRequested, captured.Model, captured.ServiceTier, captured.Reasoning.Effort)
	}
}

func TestChatGPTStream_IncludesNormalizedServiceTier(t *testing.T) {
	origClient := chatGPTHTTPClient
	defer func() { chatGPTHTTPClient = origClient }()

	var captured ResponsesRequest
	chatGPTHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/models") {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"gpt-5.5","supported_reasoning_levels":["medium"],"service_tiers":[{"id":"priority"}]}]}`))}, nil
		}
		if got := req.Header.Get("originator"); got != "term-llm" {
			t.Fatalf("originator = %q, want %q", got, chatGPTOriginator)
		}
		if got := req.Header.Get("User-Agent"); got != chatGPTUserAgent() {
			t.Fatalf("User-Agent = %q, want %q", got, chatGPTUserAgent())
		}
		if got := req.Header.Get("version"); got != "" {
			t.Fatalf("version = %q, want omitted (not a Codex application)", got)
		}
		must.NoErr(t, json.NewDecoder(req.Body).Decode(&captured), "decode request")
		return &http.Response{
			StatusCode: http.StatusOK,
			Body: io.NopCloser(strings.NewReader(strings.Join([]string{
				`event: response.completed`,
				`data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
				`data: [DONE]`,
			}, "\n"))),
			Header: make(http.Header),
		}, nil
	})}

	provider := NewChatGPTProviderWithCreds(&credentials.ChatGPTCredentials{
		AccessToken: "test-token",
		AccountID:   "test-account",
		ExpiresAt:   time.Now().Add(1 * time.Hour).Unix(),
	}, "gpt-5.5-medium")

	stream, err := provider.Stream(context.Background(), Request{
		Messages:    []Message{UserText("hello")},
		ServiceTier: "fast",
	})
	must.NoErr(t, err, "stream creation failed")
	defer stream.Close()
	drainStreamToDone(t, stream)

	if captured.ServiceTier != ServiceTierFast {
		t.Fatalf("service_tier = %q, want %q", captured.ServiceTier, ServiceTierFast)
	}
}

func TestChatGPTStream_IncludesProviderDefaultServiceTier(t *testing.T) {
	origClient := chatGPTHTTPClient
	defer func() { chatGPTHTTPClient = origClient }()

	var captured ResponsesRequest
	chatGPTHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/models") {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"gpt-5.5","supported_reasoning_levels":["medium"],"service_tiers":[{"id":"priority"}]}]}`))}, nil
		}
		must.NoErr(t, json.NewDecoder(req.Body).Decode(&captured), "decode request")
		return &http.Response{
			StatusCode: http.StatusOK,
			Body: io.NopCloser(strings.NewReader(strings.Join([]string{
				`event: response.completed`,
				`data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
				`data: [DONE]`,
			}, "\n"))),
			Header: make(http.Header),
		}, nil
	})}

	provider := NewChatGPTProviderWithCredsAndOptions(&credentials.ChatGPTCredentials{
		AccessToken: "test-token",
		AccountID:   "test-account",
		ExpiresAt:   time.Now().Add(1 * time.Hour).Unix(),
	}, "gpt-5.5-medium", ChatGPTProviderOptions{ServiceTier: "fast"})

	stream, err := provider.Stream(context.Background(), Request{Messages: []Message{UserText("hello")}})
	must.NoErr(t, err, "stream creation failed")
	defer stream.Close()
	drainStreamToDone(t, stream)

	if captured.ServiceTier != ServiceTierFast {
		t.Fatalf("service_tier = %q, want %q", captured.ServiceTier, ServiceTierFast)
	}
}

func TestChatGPTStream_ServiceTierOverrideCanClearProviderDefault(t *testing.T) {
	origClient := chatGPTHTTPClient
	defer func() { chatGPTHTTPClient = origClient }()

	var captured ResponsesRequest
	chatGPTHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		must.NoErr(t, json.NewDecoder(req.Body).Decode(&captured), "decode request")
		return &http.Response{
			StatusCode: http.StatusOK,
			Body: io.NopCloser(strings.NewReader(strings.Join([]string{
				`event: response.completed`,
				`data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
				`data: [DONE]`,
			}, "\n"))),
			Header: make(http.Header),
		}, nil
	})}

	provider := NewChatGPTProviderWithCredsAndOptions(&credentials.ChatGPTCredentials{
		AccessToken: "test-token",
		AccountID:   "test-account",
		ExpiresAt:   time.Now().Add(1 * time.Hour).Unix(),
	}, "gpt-5.5-medium", ChatGPTProviderOptions{ServiceTier: "fast"})

	stream, err := provider.Stream(context.Background(), Request{
		Messages:       []Message{UserText("hello")},
		ServiceTierSet: true,
	})
	must.NoErr(t, err, "stream creation failed")
	defer stream.Close()
	drainStreamToDone(t, stream)

	if captured.ServiceTier != "" {
		t.Fatalf("service_tier = %q, want omitted", captured.ServiceTier)
	}
}

func TestChatGPTStream_OmitsReasoningSummaryDeliveryOverride(t *testing.T) {
	origClient := chatGPTHTTPClient
	defer func() { chatGPTHTTPClient = origClient }()

	var captured map[string]any
	chatGPTHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		must.NoErr(t, json.NewDecoder(req.Body).Decode(&captured), "decode request")
		return &http.Response{
			StatusCode: http.StatusOK,
			Body: io.NopCloser(strings.NewReader(strings.Join([]string{
				`event: response.completed`,
				`data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
				`data: [DONE]`,
			}, "\n"))),
			Header: make(http.Header),
		}, nil
	})}

	provider := NewChatGPTProviderWithCreds(&credentials.ChatGPTCredentials{
		AccessToken: "test-token",
		AccountID:   "test-account",
		ExpiresAt:   time.Now().Add(1 * time.Hour).Unix(),
	}, "gpt-5.5-xhigh")

	stream, err := provider.Stream(context.Background(), Request{Messages: []Message{UserText("hello")}})
	must.NoErr(t, err, "stream creation failed")
	defer stream.Close()
	drainStreamToDone(t, stream)

	if streamOptions, ok := captured["stream_options"]; ok {
		t.Fatalf("stream_options = %#v, want omitted", streamOptions)
	}
}

func TestChatGPTStream_ReasoningSummaryByOutputIndex(t *testing.T) {
	origClient := chatGPTHTTPClient
	defer func() {
		chatGPTHTTPClient = origClient
	}()

	sse := strings.Join([]string{
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"reasoning","id":"rs_chatgpt_idx","encrypted_content":"enc_chatgpt_idx"}}`,
		`event: response.reasoning_summary_text.delta`,
		`data: {"type":"response.reasoning_summary_text.delta","output_index":1,"delta":"summary via output index"}`,
		`event: response.output_item.done`,
		`data: {"type":"response.output_item.done","output_index":1,"item":{"type":"reasoning","id":"rs_chatgpt_idx","encrypted_content":"enc_chatgpt_idx"}}`,
		`event: response.completed`,
		`data: {"type":"response.completed","response":{"usage":{"input_tokens":10,"output_tokens":2,"input_tokens_details":{"cached_tokens":4},"output_tokens_details":{"reasoning_tokens":1},"total_tokens":12}}}`,
		`data: [DONE]`,
	}, "\n")

	chatGPTHTTPClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(sse)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	provider := NewChatGPTProviderWithCreds(&credentials.ChatGPTCredentials{
		AccessToken: "test-token",
		AccountID:   "test-account",
		ExpiresAt:   time.Now().Add(1 * time.Hour).Unix(),
	}, "gpt-5.2")

	stream, err := provider.Stream(context.Background(), Request{
		Model:    "gpt-5.2",
		Messages: []Message{UserText("hello")},
	})
	must.NoErr(t, err, "stream creation failed")
	defer stream.Close()

	var reasoningEvent *Event
	var usageEvent *Event
	for {
		event, recvErr := stream.Recv()
		if recvErr == io.EOF {
			break
		}
		must.NoErr(t, recvErr, "stream recv failed")
		if event.Type == EventReasoningDelta {
			ev := event
			reasoningEvent = &ev
		}
		if event.Type == EventUsage {
			ev := event
			usageEvent = &ev
		}
		if event.Type == EventDone {
			break
		}
	}

	if reasoningEvent == nil {
		t.Fatal("expected reasoning event")
	}
	if reasoningEvent.Text != "summary via output index" {
		t.Fatalf("expected reasoning summary from output_index delta, got %q", reasoningEvent.Text)
	}
	if reasoningEvent.ReasoningKind != ReasoningKindSummary {
		t.Fatalf("expected reasoning kind summary, got %q", reasoningEvent.ReasoningKind)
	}
	if reasoningEvent.ReasoningItemID != "rs_chatgpt_idx" {
		t.Fatalf("expected reasoning item id rs_chatgpt_idx, got %q", reasoningEvent.ReasoningItemID)
	}
	if reasoningEvent.ReasoningEncryptedContent != "enc_chatgpt_idx" {
		t.Fatalf("expected encrypted content enc_chatgpt_idx, got %q", reasoningEvent.ReasoningEncryptedContent)
	}
	if usageEvent == nil || usageEvent.Use == nil {
		t.Fatal("expected usage event")
	}
	if usageEvent.Use.ProviderRawInputTokens != 10 {
		t.Fatalf("provider raw input tokens = %d, want 10", usageEvent.Use.ProviderRawInputTokens)
	}
	if usageEvent.Use.ProviderTotalTokens != 12 {
		t.Fatalf("provider total tokens = %d, want 12", usageEvent.Use.ProviderTotalTokens)
	}
	if usageEvent.Use.ReasoningTokens != 1 {
		t.Fatalf("reasoning tokens = %d, want 1", usageEvent.Use.ReasoningTokens)
	}
}

func TestChatGPTProviderResetConversationClearsResponsesState(t *testing.T) {
	provider := NewChatGPTProviderWithCreds(&credentials.ChatGPTCredentials{
		AccessToken: "test-token",
		AccountID:   "test-account",
		ExpiresAt:   time.Now().Add(time.Hour).Unix(),
	}, "gpt-5.6-luna")
	provider.responsesClient = NewChatGPTResponsesClient(provider.creds)
	provider.responsesClient.LastResponseID = "resp_previous"
	provider.responsesClient.SetResponseStateSessionID("benchmark-old")

	provider.ResetConversation()

	if provider.responsesClient.LastResponseID != "" || provider.responsesClient.ResponseStateSessionID() != "" {
		t.Fatalf("responses state was not reset: id=%q session=%q", provider.responsesClient.LastResponseID, provider.responsesClient.ResponseStateSessionID())
	}
}

func TestChatGPTStreamOmitsUnsupportedOutputLimit(t *testing.T) {
	originalClient := chatGPTHTTPClient
	defer func() { chatGPTHTTPClient = originalClient }()

	var body []byte
	var sessionID string
	chatGPTHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		sessionID = req.Header.Get("session_id")
		var err error
		body, err = io.ReadAll(req.Body)
		must.NoErr(t, err, "read request")
		return &http.Response{
			StatusCode: http.StatusOK,
			Body: io.NopCloser(strings.NewReader(strings.Join([]string{
				`event: response.completed`,
				`data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
				`data: [DONE]`,
			}, "\n"))),
			Header: make(http.Header),
		}, nil
	})}

	provider := NewChatGPTProviderWithCreds(&credentials.ChatGPTCredentials{
		AccessToken: "test-token",
		AccountID:   "test-account",
		ExpiresAt:   time.Now().Add(time.Hour).Unix(),
	}, "gpt-5.6-luna-low")
	stream, err := provider.Stream(context.Background(), Request{
		SessionID:       "benchmark-unique-request",
		Messages:        []Message{UserText("hello")},
		MaxOutputTokens: 77,
	})
	must.NoErr(t, err, "stream creation failed")
	defer stream.Close()
	drainStreamToDone(t, stream)

	var payload map[string]any
	must.NoErr(t, json.Unmarshal(body, &payload), "decode request")
	if sessionID != "benchmark-unique-request" {
		t.Fatalf("session_id header = %q", sessionID)
	}
	if got, ok := payload["max_output_tokens"]; ok {
		t.Fatalf("unsupported max_output_tokens was forwarded: %v", got)
	}
	if _, ok := payload["temperature"]; ok {
		t.Fatalf("temperature should be omitted for unsupported ChatGPT benchmark control: %v", payload["temperature"])
	}
	if _, ok := payload["top_p"]; ok {
		t.Fatalf("top_p should be omitted: %v", payload["top_p"])
	}
}

func TestChatGPTWebSocketUsesTermLLMIdentity(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for key, want := range map[string]string{"originator": "term-llm", "User-Agent": chatGPTUserAgent(), "version": "", "Authorization": "Bearer test-token", "ChatGPT-Account-ID": "test-account", "OpenAI-Beta": responsesWebSocketBetaHeader} {
			if got := r.Header.Get(key); got != want {
				t.Errorf("%s = %q, want %q", key, got, want)
			}
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		var request map[string]any
		if err := conn.ReadJSON(&request); err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		if request["model"] != "gpt-6-astra" || request["type"] != "response.create" {
			t.Errorf("unexpected request: %#v", request)
		}
		_ = conn.WriteJSON(map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp_identity"}})
	}))
	defer server.Close()
	client := NewChatGPTResponsesClient(&credentials.ChatGPTCredentials{AccessToken: "test-token", AccountID: "test-account"})
	client.BaseURL = server.URL
	client.UseWebSocket = true
	client.WebSocketPoolKey = ""
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := client.Stream(ctx, ResponsesRequest{Model: "gpt-6-astra", Input: []ResponsesInputItem{{Type: "message", Role: "user", Content: "hi"}}, ForceWebSocket: true}, false)
	must.NoErr(t, err)
	defer stream.Close()
	drainStreamToDone(t, stream)
}

func TestSubscriptionProviderDefaultModelsMatchConfig(t *testing.T) {
	if chatGPTDefaultModel != config.DefaultProviderModel("chatgpt") {
		t.Fatalf("chatgpt default model = %q, want %q", chatGPTDefaultModel, config.DefaultProviderModel("chatgpt"))
	}
	if copilotDefaultModel != config.DefaultProviderModel("copilot") {
		t.Fatalf("copilot default model = %q, want %q", copilotDefaultModel, config.DefaultProviderModel("copilot"))
	}
}
