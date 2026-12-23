package anthropic

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/llm/cachewarm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

type warmTransport func(*http.Request) (*http.Response, error)

func (f warmTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type warmTool struct{ delay time.Duration }

func (warmTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "wait_agent", Schema: map[string]any{"type": "object"}}
}
func (warmTool) Preview(json.RawMessage) string { return "" }
func (w warmTool) Execute(context.Context, json.RawMessage) (core.ToolOutput, error) {
	time.Sleep(w.delay)
	return core.TextOutput("done"), nil
}

const (
	warmToolTurn = `data: {"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":6000,"cache_creation_input_tokens":500}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"wait_agent","input":{}}}

data: {"type":"content_block_stop","index":0}

data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":7}}

data: {"type":"message_stop"}

`
	warmFinalTurn = `data: {"type":"message_start","message":{"usage":{"input_tokens":20,"cache_read_input_tokens":6500}}}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}

data: {"type":"message_stop"}

`
	warmHit = `{"type":"message","content":[],"stop_reason":"max_tokens","usage":{"input_tokens":10,"cache_read_input_tokens":6500,"output_tokens":0}}`
)

type warmRequest struct {
	at      time.Duration
	url     string
	header  http.Header
	payload map[string]any
}

type warmRun struct {
	baseURL, model string
	key            string
	thinking       int64
	extended       bool
	search         bool
	choice         core.ToolChoice
	status         int
	warm           string
	keepalive      cachewarm.Settings
	toolTime       time.Duration // ten minutes by default

	requests []warmRequest
	used     []time.Duration
	usage    core.Usage
}

// run has the engine wait for a tool in fake time.
func (w *warmRun) run(t *testing.T) {
	t.Helper()
	toolTime := cmp.Or(w.toolTime, 10*time.Minute)
	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		httpClient := &http.Client{Transport: warmTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodGet { // a proxy route's model catalog
				return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
			}
			request := warmRequest{at: time.Since(begin), url: r.URL.String(), header: r.Header.Clone()}
			if err := json.NewDecoder(r.Body).Decode(&request.payload); err != nil {
				return nil, err
			}
			w.requests = append(w.requests, request)
			status, contentType, body := http.StatusOK, "text/event-stream", warmFinalTurn
			if len(w.requests) == 1 {
				body = warmToolTurn
			} else if request.at < toolTime {
				contentType, body = "application/json", warmHit
				if w.warm != "" {
					body = w.warm
				}
				if w.status != 0 {
					status = w.status
				}
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {contentType}, "Location": {"https://elsewhere.example/"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})}
		if w.baseURL == "" {
			w.baseURL = anthropicDefaultBaseURL
		}
		client, err := newAnthropicClient("test-key", w.baseURL, httpClient)
		if err != nil {
			t.Fatal(err)
		}
		if w.model == "" {
			w.model = "claude-opus-5-6"
		}
		eng := engine.NewEngine(&AnthropicProvider{client: client, model: w.model, thinkingBudget: w.thinking}, nil)
		tool := warmTool{toolTime}
		eng.RegisterTool(tool)
		eng.SetCacheKeepalive(func(string) cachewarm.Settings { return w.keepalive })
		ctx := core.WithPromptCacheLifetime(t.Context(), "chat", func(context.Context) bool { return w.extended }, func(_ context.Context, at time.Time) {
			w.used = append(w.used, at.Sub(begin))
		})
		stream, err := eng.Stream(ctx, core.Request{
			SessionID: "chat", MaxTurns: 5, Tools: []core.ToolSpec{tool.Spec()}, ToolChoice: w.choice, Search: w.search,
			Messages: []core.Message{core.SystemText("Be brief."), core.UserText("wait for the agent")},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		for {
			event, err := stream.Recv()
			if err == io.EOF {
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if event.Err != nil {
				t.Error(event.Err)
			}
			if event.Type == core.EventUsage && event.Use != nil {
				w.usage.Add(*event.Use)
			}
		}
	})
}

func TestPromptWarmingRepeatsTheRequestWithoutOutput(t *testing.T) {
	w := &warmRun{}
	w.run(t)
	if len(w.requests) != 4 || w.requests[1].at != anthropicWarmInterval || w.requests[2].at != 2*anthropicWarmInterval {
		t.Fatalf("requests = %+v", w.requests)
	}
	first := w.requests[0]
	for _, warm := range w.requests[1:3] {
		if warm.payload["max_tokens"] != 0.0 || warm.payload["stream"] != false {
			t.Errorf("max_tokens = %v, stream = %v", warm.payload["max_tokens"], warm.payload["stream"])
		}
		// Anything else that differs could miss the cache.
		warm.payload["max_tokens"], warm.payload["stream"] = first.payload["max_tokens"], first.payload["stream"]
		if !reflect.DeepEqual(warm.payload, first.payload) || !reflect.DeepEqual(warm.header["Anthropic-Beta"], first.header["Anthropic-Beta"]) || warm.url != first.url {
			t.Errorf("warming request %s %v\n%v\ndiffers from the turn %s %v\n%v", warm.url, warm.header, warm.payload, first.url, first.header, first.payload)
		}
	}
	if len(w.used) != 2 || w.used[0] != anthropicWarmInterval {
		t.Errorf("cache uses = %v", w.used)
	}
	if w.usage.CachedInputTokens != 12_500 || w.usage.OutputTokens != 10 {
		t.Errorf("turn usage includes the warming requests: %+v", w.usage)
	}
}

// A repeat reads what the turn read or wrote, and pays for the rest again.
func TestPromptWarmingExpectsTheFinishedPrompt(t *testing.T) {
	for name, tc := range map[string]struct{ usage, want core.Usage }{
		"read and wrote": {core.Usage{InputTokens: 700, CachedInputTokens: 6000, CacheWriteTokens: 500, OutputTokens: 900}, core.Usage{InputTokens: 700, CachedInputTokens: 6500}},
		"first write":    {core.Usage{CacheWriteTokens: 9000}, core.Usage{CachedInputTokens: 9000}},
	} {
		client, err := newAnthropicClient("test-key", anthropicDefaultBaseURL, http.DefaultClient)
		if err != nil {
			t.Fatal(err)
		}
		var got core.Usage
		var call anthropicCall
		ctx := core.WithPromptWarmCapture(t.Context(), func(warm core.PromptWarm) { got = warm.Expect })
		(&AnthropicProvider{client: client}).offerPromptWarm(ctx, &anthropicMessagesRequest{}, &call, core.Request{})
		call.completed(&tc.usage)
		if got != tc.want {
			t.Errorf("%s: expects %+v, want %+v", name, got, tc.want)
		}
	}
}

func TestPromptKeepaliveSettings(t *testing.T) {
	for name, tc := range map[string]struct {
		settings cachewarm.Settings
		want     int
	}{
		"defaults":      {cachewarm.Settings{}, 2},
		"off":           {cachewarm.Settings{Enabled: new(false)}, 0},
		"frequent":      {cachewarm.Settings{Interval: time.Minute, MaxRequests: 8}, 8},
		"longest":       {cachewarm.Settings{Interval: 285 * time.Second}, 2},
		"cache expired": {cachewarm.Settings{Enabled: new(true), Interval: 286 * time.Second}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			w := &warmRun{keepalive: tc.settings}
			w.run(t)
			if got := len(w.requests) - 2; got != tc.want {
				t.Errorf("sent %d keepalives, want %d", got, tc.want)
			}
		})
	}
}

// The last default request goes out after 27 minutes, so the cache outlives a
// wait of about half an hour.
func TestPromptKeepaliveRequestLimit(t *testing.T) {
	for limit, want := range map[int]int{0: 6, 3: 3, 8: 8} {
		w := &warmRun{keepalive: cachewarm.Settings{MaxRequests: limit}, toolTime: 100 * time.Hour}
		w.run(t)
		if got := len(w.requests) - 2; got != want {
			t.Errorf("max_requests %d: sent %d keepalives, want %d", limit, got, want)
			continue
		}
		if last, at := w.requests[want].at, time.Duration(want)*270*time.Second; last != at {
			t.Errorf("max_requests %d: last keepalive at %v, want %v", limit, last, at)
		}
	}
}

func TestPromptWarmingMakesOneAttempt(t *testing.T) {
	for name, w := range map[string]*warmRun{
		"rejected":     {status: http.StatusBadRequest},
		"unauthorized": {status: http.StatusUnauthorized},
		"rate limited": {status: http.StatusTooManyRequests},
		"overloaded":   {status: 529},
		"redirected":   {status: http.StatusTemporaryRedirect},
		"no usage":     {warm: `{"type":"message"}`},
		"output":       {warm: strings.ReplaceAll(warmHit, `"output_tokens":0`, `"output_tokens":5`)},
		"miss":         {warm: `{"usage":{"input_tokens":10,"cache_creation_input_tokens":6500}}`},
	} {
		t.Run(name, func(t *testing.T) {
			w.run(t)
			if len(w.requests) != 3 || w.requests[1].at != anthropicWarmInterval || w.requests[2].at != 10*time.Minute {
				t.Fatalf("requests = %+v", w.requests)
			}
			if len(w.used) != 0 {
				t.Errorf("cache uses = %v", w.used)
			}
		})
	}
}

func TestPromptWarmingSkipsUnsuitableRequests(t *testing.T) {
	for name, w := range map[string]*warmRun{
		"1-hour cache":    {extended: true},
		"another gateway": {baseURL: "https://gateway.example"},
		"forced tool":     {choice: core.ToolChoice{Mode: core.ToolChoiceName, Name: "wait_agent"}, model: "claude-haiku-4-5"},
		"budget thinking": {model: "claude-haiku-4-5", thinking: 2048},
		"web search":      {search: true},
	} {
		t.Run(name, func(t *testing.T) {
			w.keepalive.Enabled = new(true) // can't force these
			w.run(t)
			if len(w.requests) != 2 {
				t.Fatalf("requests = %+v", w.requests)
			}
		})
	}
}

// Several services speak the Messages protocol behind the credential proxy; only
// a route advertised as Anthropic's API promises that max_tokens 0 is free.
func TestPromptWarmingThroughACredentialProxy(t *testing.T) {
	const host = "https://anthropic-warm-proxy.example"
	if err := proxyclient.Register([]proxyclient.Binding{
		{Root: host + "/plan", InferenceProfile: "anthropic", Token: "test-key"},
		{Root: host + "/opencode-go", Token: "test-key"},
		{Root: host + "/other", InferenceProfile: "openai_compat", Token: "test-key"},
		{Root: host + "/stranger", InferenceProfile: "anthropic", Token: "another-key"},
		{Root: host + "/oauth", InferenceProfile: "anthropic", Kind: "chatgpt", Token: "test-key"},
		{Root: host + "/shadowed", InferenceProfile: "anthropic", Token: "test-key"},
		{Root: host + "/shadowed/v1/messages", Token: "test-key"},
	}); err != nil {
		t.Fatal(err)
	}
	for path, warmed := range map[string]int{
		"/plan": 2, "/opencode-go": 0, "/other": 0, "/stranger": 0, "/oauth": 0, "/shadowed": 0, "/plan/child": 0, "/missing": 0,
	} {
		t.Run(path[1:], func(t *testing.T) {
			w := &warmRun{baseURL: host + path}
			w.run(t)
			if len(w.requests) != 2+warmed {
				t.Fatalf("sent %d requests, want 2 turns and %d warming", len(w.requests), warmed)
			}
			for _, request := range w.requests {
				if request.url != w.requests[0].url || !strings.HasPrefix(request.url, host+path+"/v1/messages") {
					t.Errorf("request sent to %s", request.url)
				}
			}
		})
	}
}
