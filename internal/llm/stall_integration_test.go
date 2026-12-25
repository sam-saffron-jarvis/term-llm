package llm

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/llm/providers/anthropic"
	"github.com/term-llm/term-llm/internal/llm/providers/gemini"
	"github.com/term-llm/term-llm/internal/llm/providers/opencompat"
	"github.com/term-llm/term-llm/internal/llm/providers/responses"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// silentFor answers every request with first, then nothing for a while, then rest.
func silentFor(silence time.Duration, first, rest string) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, upstream := io.Pipe()
		go func() {
			defer upstream.Close()
			if _, err := io.WriteString(upstream, first); err == nil {
				time.Sleep(silence)
				_, _ = io.WriteString(upstream, rest)
			}
		}()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: body, Request: req}, nil
	})}
}

func readToEnd(stream core.Stream) (text string, err error) {
	defer stream.Close()
	for {
		event, err := stream.Recv()
		switch {
		case err == io.EOF:
			return text, nil
		case err != nil:
			return text, err
		case event.Type == core.EventError:
			return text, event.Err
		case event.Type == core.EventTextDelta:
			text += event.Text
		}
	}
}

const (
	chatStart = `data: {"choices":[{"index":0,"delta":{"content":"slow"}}]}` + "\n\n"
	chatEnd   = `data: {"choices":[{"index":0,"delta":{"content":" answer"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
)

func TestStalledResponseCountsAsLost(t *testing.T) {
	request := core.Request{Messages: []core.Message{core.UserText("hi")}}
	ask := func(provider core.Provider, request core.Request) func(context.Context, *http.Client) (core.Stream, error) {
		return func(ctx context.Context, client *http.Client) (core.Stream, error) {
			old := defaultHTTPClient
			defaultHTTPClient = client
			defer func() { defaultHTTPClient = old }()
			return provider.Stream(ctx, request)
		}
	}
	search := request
	search.Search = true
	for _, tc := range []struct {
		name, first string
		stream      func(context.Context, *http.Client) (core.Stream, error)
	}{
		{"Responses", `data: {"type":"response.created","response":{"id":"r1"}}` + "\n\n", func(ctx context.Context, client *http.Client) (core.Stream, error) {
			return (&responses.ResponsesClient{BaseURL: "https://example.test/v1/responses", HTTPClient: client}).Stream(ctx, responses.ResponsesRequest{
				Model: "gpt-test", Stream: true, Input: []responses.ResponsesInputItem{{Type: "message", Role: "user", Content: "hi"}},
			}, false)
		}},
		{"Anthropic", `data: {"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n", func(ctx context.Context, client *http.Client) (core.Stream, error) {
			return anthropic.NewMessagesProvider("key", "https://example.test", "claude-test", client, "test").Stream(ctx, request)
		}},
		{"Gemini", `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"slow"}]}}]}` + "\n\n", func(ctx context.Context, client *http.Client) (core.Stream, error) {
			return gemini.NewWithOptions("key", "gemini-test", gemini.Options{Client: client}).Stream(ctx, request)
		}},
		{"OpenRouter", chatStart, ask(opencompat.NewOpenRouterProvider("key", "model", "", ""), request)},
		{"Venice", chatStart, ask(opencompat.NewVeniceProvider("key", "model"), request)},
		{"xAI", chatStart, ask(opencompat.NewXAIProvider("key", "model"), request)},
		{"xAI search", `data: {"type":"response.created"}` + "\n\n", ask(opencompat.NewXAIProvider("key", "model"), search)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				defer time.Sleep(time.Hour) // Lets the upstream finish.
				started := time.Now()
				stream, err := tc.stream(t.Context(), silentFor(20*time.Minute, tc.first, ""))
				must.NoErr(t, err)
				_, err = readToEnd(stream)
				var incomplete *corestream.StreamIncompleteError
				if !errors.As(err, &incomplete) || !isRetryable(err) {
					t.Errorf("error = %v, want one that's retried", err)
				}
				if waited := time.Since(started); waited != 5*time.Minute {
					t.Errorf("gave up after %v", waited)
				}
			})
		})
	}
}

// A model on someone's own machine can take this long to read a prompt or to
// write a tool call.
func TestSelfHostedModelsMayStaySilent(t *testing.T) {
	for _, providerType := range []config.ProviderType{config.ProviderTypeOpenAICompat, config.ProviderTypeVLLM} {
		t.Run(string(providerType), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				defer time.Sleep(time.Hour)
				if text, err := askSelfHosted(t, providerType, silentFor(20*time.Minute, chatStart, chatEnd)); text != "slow answer" || err != nil {
					t.Errorf("received %q, %v", text, err)
				}
			})
		})
	}
}

func askSelfHosted(t *testing.T, providerType config.ProviderType, client *http.Client) (string, error) {
	t.Helper()
	old := selfHostedHTTPClient
	selfHostedHTTPClient = client
	defer func() { selfHostedHTTPClient = old }()
	provider, err := NewProviderByName(&config.Config{Providers: map[string]config.ProviderConfig{
		"local": {Type: providerType, BaseURL: "http://127.0.0.1:1/v1", Model: "model"},
	}}, "local", "")
	must.NoErr(t, err)
	stream, err := provider.Stream(t.Context(), core.Request{Messages: []core.Message{core.UserText("hi")}})
	must.NoErr(t, err)
	return readToEnd(stream)
}

// startAfter connects client to a server that takes a while to start each
// response. It counts the requests.
func startAfter(client *http.Client, wait time.Duration) (requests *int) {
	requests = new(int)
	client.Transport.(*http.Transport).DialContext = func(context.Context, string, string) (net.Conn, error) {
		*requests++
		conn, server := net.Pipe()
		go func() {
			defer server.Close()
			if req, err := http.ReadRequest(bufio.NewReader(server)); err == nil {
				_, _ = io.Copy(io.Discard, req.Body)
				time.Sleep(wait)
				_, _ = io.WriteString(server, "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n"+chatStart+chatEnd)
			}
		}()
		return conn, nil
	}
	return requests
}

// Some servers don't even start their response until they have read the prompt.
func TestSelfHostedModelsMayStartLate(t *testing.T) {
	for _, providerType := range []config.ProviderType{config.ProviderTypeOpenAICompat, config.ProviderTypeVLLM} {
		t.Run(string(providerType), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				defer time.Sleep(2 * time.Hour)
				client := newSelfHostedHTTPClient()
				startAfter(client, 29*time.Minute)
				if text, err := askSelfHosted(t, providerType, client); text != "slow answer" || err != nil {
					t.Errorf("received %q, %v", text, err)
				}

				started, requests := time.Now(), startAfter(client, time.Hour)
				_, err := askSelfHosted(t, providerType, client)
				if waited := time.Since(started); err == nil || waited != 30*time.Minute || *requests != 1 {
					t.Errorf("no response: %v after %v and %d requests", err, waited, *requests)
				}
			})
		})
	}
}

func TestSelfHostedModelListsMustStartSoon(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer time.Sleep(time.Hour)
		old := defaultHTTPClient
		defaultHTTPClient = newStreamingHTTPClient()
		defer func() { defaultHTTPClient = old }()
		startAfter(defaultHTTPClient, 29*time.Minute)
		started := time.Now()
		_, err := opencompat.NewVLLMProviderFull("http://127.0.0.1:1/v1", "", "", "model", "", nil).ListModels(t.Context())
		if waited := time.Since(started); err == nil || waited != 2*time.Minute {
			t.Errorf("model list: %v after %v", err, waited)
		}
	})
}
