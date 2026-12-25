package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

// Independent wire client: negotiate an older protocol, retain the downstream
// handle, and parse one JSON-RPC response (JSON or request-scoped SSE).
type demoHTTP struct {
	t                                 *testing.T
	client                            *http.Client
	endpoint, bearer, origin, session string
}

const demoInit = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"http-reader","version":"1"}}}`

func (c *demoHTTP) request(method, body string) *http.Response {
	c.t.Helper()
	req, err := http.NewRequestWithContext(c.t.Context(), method, c.endpoint, strings.NewReader(body))
	must.NoErr(c.t, err, "invalid client URL")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", "demo=not-for-upstream")
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	if c.origin != "" {
		req.Header.Set("Origin", c.origin)
	}
	if c.session != "" {
		req.Header.Set("Mcp-Session-Id", c.session)
		req.Header.Set("Mcp-Protocol-Version", "2025-06-18")
	}
	res, err := c.client.Do(req)
	must.NoErr(c.t, err, "client request failed")
	return res
}

func (c *demoHTTP) send(method, body string, want int) string {
	c.t.Helper()
	res := c.request(method, body)
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != want {
		c.t.Fatalf("%s: status %d, want %d (read error %v)", method, res.StatusCode, want, err)
	}
	if res.Header.Get("Set-Cookie") != "" || strings.Contains(res.Header.Get("WWW-Authenticate"), "resource_metadata") || strings.Contains(string(data), "access-first") {
		c.t.Fatal("upstream credentials or challenge exposed")
	}
	if id := res.Header.Get("Mcp-Session-Id"); id != "" {
		c.session = id
	}
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		for line := range strings.SplitSeq(string(data), "\n") {
			if value, found := strings.CutPrefix(line, "data:"); found && strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		}
		c.t.Fatal("missing SSE event")
	}
	return string(data)
}

func (c *demoHTTP) read() {
	c.t.Helper()
	var rpc struct {
		ID     int
		Result struct {
			ProtocolVersion string
			Tools           []struct{ Name string }
			Content         []struct{ Text string }
		}
	}
	decode := func(body string, id int) {
		c.t.Helper()
		if json.Unmarshal([]byte(c.send("POST", body, 200)), &rpc) != nil || rpc.ID != id {
			c.t.Fatal("unexpected RPC response")
		}
	}
	decode(demoInit, 1)
	if rpc.Result.ProtocolVersion != "2025-06-18" || c.session == "" {
		c.t.Fatal("initialize negotiation or session failed")
	}
	c.send("POST", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, 202)
	decode(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, 2)
	if len(rpc.Result.Tools) != 1 || rpc.Result.Tools[0].Name != "read_sample" {
		c.t.Fatal("tools/list failed")
	}
	decode(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read_sample","arguments":{}}}`, 3)
	if len(rpc.Result.Content) != 1 || rpc.Result.Content[0].Text != "sample value" {
		c.t.Fatal("tools/call failed")
	}
}
