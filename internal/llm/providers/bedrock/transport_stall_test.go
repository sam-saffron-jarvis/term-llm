package bedrock

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/llm/providers/anthropic"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type silentBedrock struct{ body io.ReadCloser }

func (s silentBedrock) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/vnd.amazon.eventstream"}}, Body: s.body}, nil
}

func TestStalledBedrockResponseCountsAsLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body, upstream := io.Pipe()
		go upstream.Write(make([]byte, 5)) // Stalls in the middle of a frame.
		transport := &bedrockTransport{region: "us-west-2", bearerToken: "test-token"}
		events, err := transport.StreamMessages(context.Background(), anthropic.TransportRequest{
			Model: "claude-test", Body: []byte(`{}`), HTTPClient: &http.Client{Transport: silentBedrock{body}},
		})
		must.NoErr(t, err)
		defer events.Close()
		started := time.Now()
		_, _, err = events.Next()
		var incomplete *corestream.StreamIncompleteError
		if waited := time.Since(started); !errors.As(err, &incomplete) || waited != corestream.StallTimeout {
			t.Errorf("error = %v after %v", err, waited)
		}
	})
}
