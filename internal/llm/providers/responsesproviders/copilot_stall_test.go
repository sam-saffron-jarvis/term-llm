package responsesproviders

import (
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/llm/core/stream"
)

func TestStalledCopilotChatResponseCountsAsLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := copilotHTTPClient
		defer func() { copilotHTTPClient = old }()
		body, upstream := io.Pipe()
		go io.WriteString(upstream, `data: {"choices":[{"index":0,"delta":{"content":"slow"}}]}`+"\n\n")
		copilotHTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body}, nil
		})}
		provider := &CopilotProvider{
			creds: &credentials.CopilotCredentials{AccessToken: "oauth-token"}, model: "gpt-4.1", apiBaseURL: "https://example.test",
			sessionToken: "token", sessionTokenExpiry: time.Now().Add(time.Hour),
		}
		started := time.Now()
		response, err := provider.streamChatCompletions(t.Context(), Request{Messages: []Message{UserText("hi")}}, "gpt-4.1")
		if err != nil {
			t.Fatal(err)
		}
		defer response.Close()
		for {
			event, err := response.Recv()
			if err != nil {
				t.Fatalf("stream ended without an error event: %v", err)
			}
			if event.Type != EventError {
				continue
			}
			var incomplete *stream.StreamIncompleteError
			if waited := time.Since(started); !errors.As(event.Err, &incomplete) || waited != stream.StallTimeout {
				t.Errorf("error = %v after %v", event.Err, waited)
			}
			return
		}
	})
}
