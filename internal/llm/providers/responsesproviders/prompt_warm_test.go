package responsesproviders

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/llm/cachewarm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/openaiapi"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

type slowTool struct {
	time.Duration
	runs int
}

func (*slowTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "wait_agent", Schema: map[string]any{"type": "object"}}
}
func (*slowTool) Preview(json.RawMessage) string { return "" }
func (s *slowTool) Execute(ctx context.Context, _ json.RawMessage) (core.ToolOutput, error) {
	s.runs++
	if core.PromptWarmCapture(ctx) != nil {
		return core.ToolOutput{}, fmt.Errorf("the tool inherited the parent's capture")
	}
	time.Sleep(s.Duration)
	return core.TextOutput("done"), nil
}

type wireRequest struct {
	at      time.Duration
	header  http.Header
	payload map[string]any
}

// respondFunc writes the response to one request.
type respondFunc func(request int) (status int, contentType, body string)

const toolCallResponse = `data: {"type":"response.output_item.done","item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"wait_agent","arguments":"{}"}}

data: {"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":3546,"output_tokens":20,"total_tokens":3566,"input_tokens_details":{"cached_tokens":3000}}}}

`

const finalResponse = `data: {"type":"response.output_text.delta","delta":"finished"}

data: {"type":"response.completed","response":{"id":"resp_2","usage":{"input_tokens":3600,"output_tokens":5,"total_tokens":3605,"input_tokens_details":{"cached_tokens":3500}}}}

`

// A capped response that even asks for the tool again, which must be ignored.
const cappedResponse = `data: {"type":"response.output_item.done","item":{"type":"function_call","id":"fc_9","call_id":"call_9","name":"wait_agent","arguments":"{}"}}

data: {"type":"response.incomplete","response":{"id":"resp_warm","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":3546,"output_tokens":16,"total_tokens":3562,"input_tokens_details":{"cached_tokens":3471}}}}

`

const prewarmResponse = `{"id":"resp_warm","status":"completed","usage":{"input_tokens":3546,"output_tokens":0,"input_tokens_details":{"cached_tokens":3540}}}`

func runWarmed(t *testing.T, provider core.Provider, client **http.Client, toolTime time.Duration, warm respondFunc) (requests []wireRequest, usage core.Usage) {
	t.Helper()
	return runSlowTool(t, cachewarm.Settings{Enabled: new(true)}, provider, client, toolTime, warm)
}

// runSlowTool has the engine wait for one slow tool. warm answers everything
// between the first turn and the last one.
func runSlowTool(t *testing.T, settings cachewarm.Settings, provider core.Provider, client **http.Client, toolTime time.Duration, warm respondFunc) (requests []wireRequest, usage core.Usage) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		original := *client
		defer func() { *client = original }()
		*client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			raw, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			request := wireRequest{at: time.Since(begin), header: req.Header.Clone()}
			if err := json.Unmarshal(raw, &request.payload); err != nil {
				return nil, err
			}
			requests = append(requests, request)
			status, contentType, body := http.StatusOK, "text/event-stream", finalResponse
			switch {
			case len(requests) == 1:
				body = toolCallResponse
			case request.at < toolTime:
				status, contentType, body = warm(len(requests) - 1)
			}
			header := http.Header{"Content-Type": {contentType}}
			if status/100 == 3 {
				header.Set("Location", "https://elsewhere.example/steal")
			}
			return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})}

		tool := &slowTool{Duration: toolTime}
		eng := engine.NewEngine(provider, nil)
		eng.RegisterTool(tool)
		eng.SetCacheKeepalive(func(string) cachewarm.Settings { return settings })
		selections := 0
		ctx := core.WithModelSelectionObserver(t.Context(), "chat", func(context.Context, core.ModelSelection) { selections++ })
		stream, err := eng.Stream(ctx, core.Request{
			SessionID: "chat", MaxTurns: 5, Tools: []core.ToolSpec{tool.Spec()},
			Messages: []core.Message{core.SystemText("Be brief."), core.UserText("wait for the agent")},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		for {
			event, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if event.Type == core.EventUsage && event.Use != nil {
				usage.Add(*event.Use)
			}
		}
		// The engine finds the selection by the stream's type.
		if selections != 2 {
			t.Errorf("observed %d model selections for 2 turns", selections)
		}
		if tool.runs != 1 {
			t.Errorf("the tool ran %d times", tool.runs)
		}
	})
	return requests, usage
}

func testCredentials() *credentials.ChatGPTCredentials {
	return &credentials.ChatGPTCredentials{AccessToken: "test-token", AccountID: "test-account", ExpiresAt: time.Now().Add(24 * 365 * 100 * time.Hour).Unix()}
}

func samePrompt(t *testing.T, first, warm wireRequest) {
	t.Helper()
	for _, key := range []string{"model", "instructions", "input", "tools", "reasoning", "text", "include"} {
		want, _ := json.Marshal(first.payload[key])
		if got, _ := json.Marshal(warm.payload[key]); string(got) != string(want) {
			t.Errorf("%s changed:\n got %s\nwant %s", key, got, want)
		}
	}
	for _, name := range []string{"Session_id", "session_id", "Authorization", "Chatgpt-Account-Id", "Originator"} {
		if got, want := warm.header.Get(name), first.header.Get(name); got != want {
			t.Errorf("header %s = %q, want %q", name, got, want)
		}
	}
}

func TestChatGPTWarmsWithCappedRequests(t *testing.T) {
	for model, interval := range map[string]time.Duration{"gpt-6-luna-low": longWarmInterval, "gpt-5.6-sol-low": longWarmInterval, "gpt-5.5-low": warmInterval} {
		t.Run(model, func(t *testing.T) {
			provider := NewChatGPTProviderWithCreds(testCredentials(), model)
			requests, usage := runWarmed(t, provider, &chatGPTHTTPClient, 2*interval+time.Minute, func(int) (int, string, string) {
				return http.StatusOK, "text/event-stream", cappedResponse
			})
			if len(requests) != 4 || requests[1].at != interval || requests[2].at != 2*interval {
				t.Fatalf("requests = %+v", requests)
			}
			for _, warm := range requests[1:3] {
				samePrompt(t, requests[0], warm)
				p := warm.payload
				if p["max_output_tokens"] != 16.0 || p["tool_choice"] != "none" || p["store"] != false || p["stream"] != true || p["previous_response_id"] != nil || p["prompt_cache_options"] != nil {
					t.Errorf("warming request = %v", p)
				}
			}
			// The conversation neither shows nor counts the discarded output.
			last, _ := json.Marshal(requests[3].payload)
			if strings.Contains(string(last), "call_9") || strings.Contains(string(last), "resp_warm") || requests[3].payload["max_output_tokens"] != nil {
				t.Errorf("next turn = %s", last)
			}
			if usage.OutputTokens != 25 || usage.CachedInputTokens != 6500 {
				t.Errorf("turn usage includes the warming requests: %+v", usage)
			}
		})
	}
}

// These requests cost more than a cache read, so the user has to ask for them.
func TestKeepaliveIsOptIn(t *testing.T) {
	openAI := func(baseURL string) core.Provider {
		return &OpenAIProvider{apiKey: "test-key", model: "gpt-5.6-sol", endpoint: openaiapi.Endpoint{BaseURL: baseURL}}
	}
	chatGPT := func() core.Provider { return NewChatGPTProviderWithCreds(testCredentials(), "gpt-6-luna-low") }
	on := new(true)
	defaults := []time.Duration{longWarmInterval, 2 * longWarmInterval, 3 * longWarmInterval}
	for name, tc := range map[string]struct {
		provider core.Provider
		client   **http.Client
		settings cachewarm.Settings
		want     []time.Duration
	}{
		"OpenAI by default":       {openAI(openaiapi.DefaultBaseURL), &defaultHTTPClient, cachewarm.Settings{}, nil},
		"ChatGPT by default":      {chatGPT(), &chatGPTHTTPClient, cachewarm.Settings{}, nil},
		"ChatGPT, only tuned":     {chatGPT(), &chatGPTHTTPClient, cachewarm.Settings{Interval: time.Hour, MaxRequests: 5}, nil},
		"ChatGPT, custom":         {chatGPT(), &chatGPTHTTPClient, cachewarm.Settings{Enabled: on, Interval: time.Hour, MaxRequests: 2}, []time.Duration{time.Hour, 2 * time.Hour}},
		"OpenAI, opted in":        {openAI(openaiapi.DefaultBaseURL), &defaultHTTPClient, cachewarm.Settings{Enabled: on}, defaults},
		"ChatGPT, opted in":       {chatGPT(), &chatGPTHTTPClient, cachewarm.Settings{Enabled: on}, defaults},
		"custom endpoint, forced": {openAI("https://gateway.example/v1"), &defaultHTTPClient, cachewarm.Settings{Enabled: on}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			requests, _ := runSlowTool(t, tc.settings, tc.provider, tc.client, 100*time.Hour, func(int) (int, string, string) {
				if tc.client == &defaultHTTPClient {
					return http.StatusOK, "application/json", prewarmResponse
				}
				return http.StatusOK, "text/event-stream", cappedResponse
			})
			if len(requests) != 2+len(tc.want) {
				t.Fatalf("sent %d requests, want 2 turns and %d keepalives", len(requests), len(tc.want))
			}
			for i, at := range tc.want {
				if requests[i+1].at != at {
					t.Errorf("keepalive %d sent at %v, want %v", i+1, requests[i+1].at, at)
				}
			}
		})
	}
}

func TestWarmingMakesOneAttempt(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"unauthorized":       {http.StatusUnauthorized, `{}`},
		"rate limited":       {http.StatusTooManyRequests, `{}`},
		"unavailable":        {http.StatusServiceUnavailable, `{}`},
		"redirected":         {http.StatusTemporaryRedirect, ``},
		"truncated":          {http.StatusOK, "data: {\"type\":\"response.created\"}\n\n"},
		"failed":             {http.StatusOK, "data: {\"type\":\"response.failed\",\"response\":{\"usage\":{\"input_tokens\":9}}}\n\n"},
		"filtered":           {http.StatusOK, strings.ReplaceAll(cappedResponse, "max_output_tokens", "content_filter")},
		"no usage":           {http.StatusOK, "data: {\"type\":\"response.completed\",\"response\":{}}\n\n"},
		"ignored the limit":  {http.StatusOK, strings.ReplaceAll(cappedResponse, `"output_tokens":16`, `"output_tokens":400`)},
		"nothing was cached": {http.StatusOK, strings.ReplaceAll(cappedResponse, `"cached_tokens":3471`, `"cached_tokens":0`)},
	} {
		t.Run(name, func(t *testing.T) {
			provider := NewChatGPTProviderWithCreds(testCredentials(), "gpt-6-luna-low")
			requests, _ := runWarmed(t, provider, &chatGPTHTTPClient, time.Hour, func(int) (int, string, string) {
				return tc.status, "text/event-stream", tc.body
			})
			if len(requests) != 3 || requests[1].at != longWarmInterval || requests[2].at != time.Hour {
				t.Fatalf("requests = %+v", requests)
			}
		})
	}
}

func TestOpenAIPrewarmsWithoutGenerating(t *testing.T) {
	provider := &OpenAIProvider{apiKey: "test-key", model: "gpt-5.6-sol", endpoint: openaiapi.Endpoint{BaseURL: openaiapi.DefaultBaseURL}}
	requests, _ := runWarmed(t, provider, &defaultHTTPClient, time.Hour, func(int) (int, string, string) {
		return http.StatusOK, "application/json", prewarmResponse
	})
	if len(requests) != 4 || requests[1].at != longWarmInterval || requests[2].at != 2*longWarmInterval {
		t.Fatalf("requests = %+v", requests)
	}
	samePrompt(t, requests[0], requests[1])
	p := requests[1].payload
	options, _ := p["prompt_cache_options"].(map[string]any)
	if options["prewarm"] != true || p["stream"] == true || p["store"] != false || p["max_output_tokens"] != nil || p["previous_response_id"] != nil {
		t.Errorf("warming request = %v", p)
	}
	if first, _ := requests[0].payload["prompt_cache_options"].(map[string]any); first["prewarm"] != nil {
		t.Error("the turn itself was sent as a prewarm")
	}
	// A stored response still continues from the turn, not from the warming.
	if previous := requests[3].payload["previous_response_id"]; previous != nil && previous != "resp_1" {
		t.Errorf("next turn continues from %v", previous)
	}
}

func TestPromptWarmPolicies(t *testing.T) {
	if !runProxyCatalogTestInChild(t) {
		return
	}
	roots := map[string]string{"openai": "https://warm-proxy.example/openai/v1", "other": "https://warm-proxy.example/other/v1", "chatgpt": "https://warm-proxy.example/chatgpt",
		"unprofiled": "https://warm-proxy.example/unprofiled", "shadowed": "https://warm-proxy.example/shadowed"}
	if err := proxyclient.Register([]proxyclient.Binding{
		{Root: roots["openai"], InferenceProfile: "openai", Token: "token"},
		{Root: roots["other"], InferenceProfile: "openai_compat", Token: "token"},
		{Root: roots["chatgpt"], InferenceProfile: "chatgpt", Kind: "chatgpt", Token: "token"},
		{Root: roots["unprofiled"], Kind: "chatgpt", Token: "token"},
		{Root: roots["shadowed"], InferenceProfile: "chatgpt", Kind: "chatgpt", Token: "token"},
		{Root: roots["shadowed"] + "/responses", InferenceProfile: "openai_compat", Kind: "chatgpt", Token: "token"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		baseURL, model string
		interval       time.Duration
		prewarm        bool
	}{
		{openaiapi.DefaultBaseURL, "gpt-5.6-sol", longWarmInterval, true},
		{openaiapi.DefaultBaseURL, "gpt-6-luna", longWarmInterval, true},
		{openaiapi.DefaultBaseURL, "gpt-6.1", longWarmInterval, true},
		{openaiapi.DefaultBaseURL, "gpt-5.5", warmInterval, false},
		{openaiapi.DefaultBaseURL, "gpt-5", warmInterval, false},
		{openaiapi.DefaultBaseURL, "o3", warmInterval, false},
		{openaiapi.DefaultBaseURL, "gpt-oss-120b", warmInterval, false},
		{"https://eu.api.openai.com/v1", "gpt-5.6-sol", longWarmInterval, true},
		{"https://api.openai.com.example/v1", "gpt-5.6-sol", 0, false},
		{"http://api.openai.com/v1", "gpt-5.6-sol", 0, false},
		{"https://gateway.example/v1", "gpt-5.6-sol", 0, false},
		{roots["other"], "gpt-5.6-sol", 0, false},
		{roots["openai"], "gpt-5.6-sol", longWarmInterval, false},
		{roots["openai"], "gpt-5.4", warmInterval, false},
	} {
		got := (&OpenAIProvider{apiKey: "token", endpoint: openaiapi.Endpoint{BaseURL: tc.baseURL}}).promptWarmPolicy(tc.model)
		if got.Interval != tc.interval || got.Prewarm != tc.prewarm {
			t.Errorf("%s %s: policy = %+v", tc.baseURL, tc.model, got)
		}
	}
	for _, tc := range []struct {
		baseURL, model, token string
		interval              time.Duration
	}{
		{"", "gpt-6-luna", "token", longWarmInterval},
		{"", "gpt-5.6-sol", "token", longWarmInterval},
		{"", "gpt-5.5", "token", warmInterval},
		{roots["chatgpt"], "gpt-6-luna", "token", longWarmInterval},
		{roots["chatgpt"], "gpt-5.4-mini", "token", warmInterval},
		{roots["chatgpt"], "gpt-6-luna", "another principal", 0},
		{roots["chatgpt"] + "/child", "gpt-6-luna", "token", 0},
		{roots["unprofiled"], "gpt-6-luna", "token", 0},
		{roots["shadowed"], "gpt-6-luna", "token", 0},
		{roots["openai"], "gpt-6-luna", "token", 0},
		{"https://gateway.example", "gpt-6-luna", "token", 0},
	} {
		provider := &ChatGPTProvider{baseURL: tc.baseURL, creds: &credentials.ChatGPTCredentials{AccessToken: tc.token}}
		if got := provider.promptWarmPolicy(tc.model); got.Interval != tc.interval || got.Prewarm {
			t.Errorf("ChatGPT %q at %q as %q: policy = %+v", tc.model, tc.baseURL, tc.token, got)
		}
	}
	if (&ChatGPTProvider{baseURL: roots["chatgpt"]}).promptWarmPolicy("gpt-6-luna").Interval != 0 {
		t.Error("warms a proxy route without credentials")
	}
}
