package ollama

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// Ollama doesn't start its response until it has read the whole prompt.
func TestOnlyChatMayStartLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer time.Sleep(time.Hour) // Lets the server finish.
		oldClient, oldChatClient := httpClient, chatHTTPClient
		defer func() { httpClient, chatHTTPClient = oldClient, oldChatClient }()
		httpClient, chatHTTPClient = newStreamingHTTPClient(2*time.Minute), newStreamingHTTPClient(stream.SelfHostedStartTimeout)
		for _, client := range []*http.Client{httpClient, chatHTTPClient} {
			client.Transport.(*http.Transport).DialContext = dialSlowServer
		}

		provider := New("http://127.0.0.1:1", "model", Options{})
		answer, err := provider.Stream(t.Context(), core.Request{Messages: []core.Message{core.UserText("hi")}})
		must.NoErr(t, err, "chat")
		defer answer.Close()
		if event, err := answer.Recv(); err != nil || event.Text != "slow answer" {
			t.Errorf("chat: %+v, %v", event, err)
		}

		started := time.Now()
		_, err = provider.ListModels(t.Context())
		if waited := time.Since(started); err == nil || waited != 2*time.Minute {
			t.Errorf("model list: %v after %v", err, waited)
		}
	})
}

// dialSlowServer connects to a server that starts each response after 29 minutes.
func dialSlowServer(context.Context, string, string) (net.Conn, error) {
	conn, server := net.Pipe()
	go func() {
		defer server.Close()
		if req, err := http.ReadRequest(bufio.NewReader(server)); err == nil {
			_, _ = io.Copy(io.Discard, req.Body)
			time.Sleep(29 * time.Minute)
			_, _ = io.WriteString(server, "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n"+`{"message":{"content":"slow answer"},"done":true,"done_reason":"stop"}`+"\n")
		}
	}()
	return conn, nil
}
