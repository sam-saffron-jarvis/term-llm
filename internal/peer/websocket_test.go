package peer

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestWebSocketUpgradeReturnsNotImplemented(t *testing.T) {
	t.Parallel()
	var called atomic.Bool
	p := newPair(t, pairConfig{handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called.Store(true) })})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/socket", nil)
	must.NoErr(t, err)
	req.Header.Set("Connection", "keep-alive, Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Key", "not-forwarded")
	resp, err := p.httpClient().Do(req)
	must.NoErr(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	must.NoErr(t, err)
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501; body=%q", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "websocket upgrade is not supported") {
		t.Fatalf("unexpected body %q", body)
	}
	if called.Load() {
		t.Fatal("handler received websocket upgrade")
	}
}
