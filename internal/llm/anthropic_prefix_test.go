package llm_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/term-llm/term-llm/internal/codemode/tool"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/providers/anthropic"
	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/testutil"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tooldiscovery"
)

type anthropicReply func() map[string]any

func anthropicText() map[string]any { return map[string]any{"type": "text", "text": "ok"} }

func anthropicToolUse(id, name string, input map[string]any) anthropicReply {
	return func() map[string]any {
		return map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}
	}
}

// anthropicChat is a conversation between the engine and a fake Anthropic API
// behind a proxy route. Anthropic caches requests by prefix, so each request
// must repeat the previous one's blocks exactly: one changed block near the
// start makes the whole conversation a cache write.
type anthropicChat struct {
	*engine.Engine
	t        *testing.T
	id       string
	provider core.Provider
	records  testutil.SessionRecords
	replies  []anthropicReply
	requests []map[string]any
	history  []core.Message
}

func newAnthropicChat(t *testing.T, id string, replies ...anthropicReply) *anthropicChat {
	t.Helper()
	c := &anthropicChat{t: t, id: id, replies: replies, history: []core.Message{core.SystemText("policy")}}
	server := httptest.NewServer(http.HandlerFunc(c.serve))
	t.Cleanup(server.Close)
	route := server.URL + "/" + id
	must.NoErr(t, proxyclient.Register([]proxyclient.Binding{{Root: route, Token: "key"}}))
	provider, err := anthropic.NewAnthropicProviderWithOptions("key", "claude-opus-5-6", anthropic.AnthropicCredAPIKey, anthropic.AnthropicProviderOptions{BaseURL: route})
	must.NoErr(t, err)
	c.provider = provider
	c.restart()
	return c
}

// restart replaces everything the process has in memory. As after a real one,
// the transcript comes back from storage and tools must be registered again.
func (c *anthropicChat) restart() {
	c.t.Helper()
	stored, err := json.Marshal(c.history)
	must.NoErr(c.t, err)
	c.history = nil
	must.NoErr(c.t, json.Unmarshal(stored, &c.history))
	c.Engine = engine.NewEngine(c.provider, nil)
	c.t.Cleanup(c.CloseCodeMode)
	c.SetSessionRecords(&c.records)
	c.SetTurnCompletedCallback(func(_ context.Context, _ int, messages []core.Message, _ core.TurnMetrics) error {
		c.history = append(c.history, messages...)
		return nil
	})
}

func (c *anthropicChat) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(c.requests) == len(c.replies) {
		c.t.Errorf("request %d: unexpected or invalid: %v", len(c.requests), err)
		http.Error(w, "unexpected", http.StatusBadRequest)
		return
	}
	withoutCacheControl(body)
	c.requests = append(c.requests, body)
	block, _ := json.Marshal(c.replies[len(c.requests)-1]())
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: {\"type\":\"message_start\",\"message\":{}}\n\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":%s}\n\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\ndata: {\"type\":\"message_stop\"}\n\n", block)
}

func (c *anthropicChat) register(tools ...core.Tool) {
	c.t.Helper()
	for _, registered := range tools {
		must.NoErr(c.t, c.RegisterTool(registered))
	}
}

func (c *anthropicChat) say(prompt string) {
	c.t.Helper()
	c.history = append(c.history, core.UserText(prompt))
	stream, err := c.Stream(c.t.Context(), core.Request{SessionID: c.id, Messages: slices.Clone(c.history), Tools: c.Tools().AllSpecs(), EnableToolDiscovery: true, MaxTurns: 10})
	must.NoErr(c.t, err)
	defer stream.Close()
	for {
		event, err := stream.Recv()
		if err == io.EOF {
			return
		}
		if err == nil && event.Type == core.EventError {
			err = event.Err
		}
		if err != nil {
			c.t.Fatalf("%s: %v", prompt, err)
		}
	}
}

// checkPrefixes fails for every request that changed what an earlier one sent.
func (c *anthropicChat) checkPrefixes() {
	c.t.Helper()
	if len(c.requests) != len(c.replies) {
		c.t.Fatalf("got %d requests, want %d", len(c.requests), len(c.replies))
	}
	for i := 1; i < len(c.requests); i++ {
		for _, field := range []string{"tools", "system"} {
			if !reflect.DeepEqual(c.requests[i-1][field], c.requests[i][field]) {
				c.t.Errorf("request %d changed %s", i, field)
			}
		}
		before, after := c.requests[i-1]["messages"].([]any), c.requests[i]["messages"].([]any)
		for j := range before {
			if j >= len(after) || !reflect.DeepEqual(before[j], after[j]) {
				c.t.Errorf("request %d changed message %d of the %d already sent:\n before %v\n after  %v", i, j, len(before), before[j], after[min(j, len(after)-1)])
				break
			}
		}
	}
}

// messagesWith returns the messages of request i that mention text.
func (c *anthropicChat) messagesWith(i int, text string) []string {
	var out []string
	for _, message := range c.requests[i]["messages"].([]any) {
		if data, _ := json.Marshal(message); strings.Contains(string(data), text) {
			out = append(out, string(data))
		}
	}
	return out
}

func withoutCacheControl(value any) {
	switch value := value.(type) {
	case map[string]any:
		delete(value, "cache_control")
		for _, child := range value {
			withoutCacheControl(child)
		}
	case []any:
		for _, child := range value {
			withoutCacheControl(child)
		}
	}
}

func TestAnthropicRequestsKeepCachedPrefixWhileScriptsChange(t *testing.T) {
	gate := &turnGate{release: make(chan struct{}), entered: make(chan struct{}, 1)}
	var c *anthropicChat
	c = newAnthropicChat(t, "cached-scripts",
		anthropicToolUse("toolu_1", "spawn_script", map[string]any{"code": "await tools.turn_gate({})", "max_wait": 0}),
		func() map[string]any {
			close(gate.release)
			return anthropicToolUse("toolu_2", "wait_script", map[string]any{"cell_id": c.CodeModeCells(c.id)[0].CellID, "max_wait": 30})()
		},
		anthropicText,
		anthropicToolUse("toolu_3", "spawn_script", map[string]any{"code": "return 1", "max_wait": 30}),
		anthropicText,
		anthropicText,
		anthropicText,
	)
	c.register(tool.NewExec(), tool.NewWait(), tool.NewCancel(), gate)
	for _, prompt := range []string{"first", "second", "third"} {
		c.say(prompt)
	}
	if got := c.messagesWith(5, "live_code_cells"); len(got) != 2 {
		t.Fatalf("script lists = %q, want one with each message after a script ran", got)
	}
	c.restart()
	c.register(tool.NewExec(), tool.NewWait(), tool.NewCancel(), gate)
	c.say("fourth")
	c.checkPrefixes()
	if got := c.messagesWith(6, "live_code_cells"); len(got) != 3 || !strings.Contains(got[2], "none") {
		t.Fatalf("script lists after a restart = %q, want that there are none last", got)
	}
}

// connectTool loads an MCP server in the middle of a turn, as skills do.
type connectTool struct{ manager *mcp.Manager }

func (connectTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "connect", Schema: map[string]any{"type": "object", "properties": map[string]any{}}}
}
func (connectTool) Preview(json.RawMessage) string { return "" }
func (c connectTool) Execute(ctx context.Context, _ json.RawMessage) (core.ToolOutput, error) {
	if failures := c.manager.Ensure(ctx, []string{"browser"}); len(failures) > 0 {
		return core.ToolOutput{}, fmt.Errorf("connect: %v", failures)
	}
	return core.TextOutput("connected"), nil
}

func TestAnthropicRequestsKeepCachedPrefixWithDeferredTools(t *testing.T) {
	servers := make(map[string]mcp.ServerConfig)
	for name, count := range map[string]int{"tracker": 30, "browser": 2} {
		server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: name, Version: "1"}, nil)
		for i := range count {
			sdkmcp.AddTool(server, &sdkmcp.Tool{Name: fmt.Sprintf("%s_action_%02d", name, i), Description: "Acts."}, func(context.Context, *sdkmcp.CallToolRequest, map[string]any) (*sdkmcp.CallToolResult, any, error) {
				return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "acted"}}}, nil, nil
			})
		}
		endpoint := httptest.NewServer(sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return server }, &sdkmcp.StreamableHTTPOptions{Stateless: true}))
		t.Cleanup(endpoint.Close)
		servers[name] = mcp.ServerConfig{URL: endpoint.URL}
	}
	c := newAnthropicChat(t, "cached-mcp",
		anthropicToolUse("toolu_1", tooldiscovery.ToolSearchName, map[string]any{"tool_names": []string{"tracker_action_07"}}),
		anthropicToolUse("toolu_2", "tracker__tracker_action_07", map[string]any{}),
		anthropicToolUse("toolu_3", "connect", map[string]any{}),
		anthropicText,
		anthropicText,
		anthropicText,
		anthropicText,
		func() map[string]any { return map[string]any{"type": "text", "text": "The tracker acted."} },
	)
	connect := func(names ...string) {
		manager := mcp.NewManagerWithConfig(&mcp.Config{Servers: servers})
		t.Cleanup(manager.StopAll)
		c.register(connectTool{manager})
		must.NoErr(t, must.ErrOf(tooldiscovery.NewPlanner(config.ToolDiscoveryConfig{}, manager, c.Engine)))
		if failures := manager.Ensure(t.Context(), names); len(failures) > 0 {
			t.Fatal(failures)
		}
	}
	connect("tracker")
	c.say("first")
	c.say("second")
	c.restart()
	connect("tracker", "browser")
	c.say("third")
	c.restart()
	connect("tracker") // a server that only a skill connected doesn't return
	c.say("fourth")
	// Compaction sends the conversation once more, when it is largest.
	must.NoErr(t, must.ErrOf(c.CompactConversation(t.Context(), core.Request{SessionID: c.id, Messages: slices.Clone(c.history)}, engine.DefaultCompactionConfig(), func() (*engine.CompactionResult, error) {
		return nil, fmt.Errorf("compaction didn't continue the conversation")
	})))
	c.checkPrefixes()

	if got := c.messagesWith(0, "- tracker: 30 tools"); len(got) != 1 || !strings.Contains(got[0], "first") {
		t.Fatalf("server list = %q, want it with the first message", got)
	}
	if got := c.messagesWith(3, "- browser: 2 tools"); len(got) != 1 || !strings.Contains(got[0], `"tool_use_id":"toolu_3"`) {
		t.Fatalf("new server = %q, want it with the result of the call that loaded it", got)
	}
	if got := c.messagesWith(5, "- tracker: 30 tools"); len(got) != 2 {
		t.Fatalf("server lists after a restart = %q, want only the first and the one with the new server", got)
	}
	if got := c.messagesWith(6, "- tracker: 30 tools"); len(got) != 3 || !strings.Contains(got[2], "fourth") || strings.Contains(got[2], "browser") {
		t.Fatalf("server lists without the new server = %q, want an update with the last message", got)
	}
	if got := c.messagesWith(7, "tool_removal"); len(got) != 0 {
		t.Fatalf("a restart unloaded tools: %q", got)
	}
}
