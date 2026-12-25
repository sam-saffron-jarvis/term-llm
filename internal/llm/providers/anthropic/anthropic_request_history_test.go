package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type toolHistoryWire struct {
	Tools    []json.RawMessage `json:"tools"`
	Messages []struct {
		Role         string                  `json:"role"`
		Content      []json.RawMessage       `json:"content"`
		OutputConfig struct{ Effort string } `json:"output_config"`
	} `json:"messages"`
	OutputConfig struct{ Effort string } `json:"output_config"`
	betas        string
}

func (w toolHistoryWire) toolNames(t *testing.T) string {
	t.Helper()
	var names []string
	for _, raw := range w.Tools {
		var tool struct{ Name, Description string }
		must.NoErr(t, json.Unmarshal(raw, &tool))
		names = append(names, tool.Name+"="+tool.Description)
	}
	return strings.Join(names, " ")
}

// systemMessages renders each tool change with the role that precedes it.
func (w toolHistoryWire) systemMessages() []string {
	var out []string
	for i, m := range w.Messages {
		if m.Role != "system" {
			continue
		}
		var blocks []string
		for _, raw := range m.Content {
			blocks = append(blocks, string(raw))
		}
		out = append(out, w.Messages[i-1].Role+">"+strings.Join(blocks, ","))
	}
	return out
}

type toolHistoryTransport struct {
	t        *testing.T
	response string
	requests []toolHistoryWire
}

func (rt *toolHistoryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	var wire toolHistoryWire
	if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
		rt.t.Error(err)
	}
	wire.betas = strings.Join(r.Header.Values("Anthropic-Beta"), ",")
	rt.requests = append(rt.requests, wire)
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(rt.response)), Request: r}, nil
}

const (
	toolHistoryThinking = `data: {"type":"message_start","message":{}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"hm","signature":"sig"}}

data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":"ok"}}

data: {"type":"message_stop"}

`
	toolHistoryTextOnly = `data: {"type":"message_start","message":{}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"ok"}}

data: {"type":"message_stop"}

`
)

// toolHistoryChat sends one user turn per call and keeps history the way a
// saved session does.
type toolHistoryChat struct {
	t        *testing.T
	provider *AnthropicProvider
	rt       *toolHistoryTransport
	history  []core.Message
}

func newToolHistoryChat(t *testing.T, baseURL string) *toolHistoryChat {
	t.Helper()
	t.Setenv("ANTHROPIC_BASE_URL", "")
	withAnthropicCache(t, []core.ModelInfo{
		{ID: "claude-opus-5-6", OutputLimit: 1000, ReasoningModes: []string{"adaptive"}},
		{ID: "claude-sonnet-4-6", OutputLimit: 1000, ReasoningModes: []string{"adaptive"}},
	})
	provider, err := NewAnthropicProviderWithOptions("key", "claude-opus-5-6", AnthropicCredAPIKey, AnthropicProviderOptions{BaseURL: baseURL})
	must.NoErr(t, err)
	rt := &toolHistoryTransport{t: t}
	provider.client.httpClient = &http.Client{Transport: rt}
	return &toolHistoryChat{t: t, provider: provider, rt: rt}
}

func (c *toolHistoryChat) send(response string, req core.Request) toolHistoryWire {
	c.t.Helper()
	c.rt.response = response
	c.history = append(c.history, core.UserText("next"))
	req.Messages = c.history
	stream, err := c.provider.Stream(context.Background(), req)
	must.NoErr(c.t, err)
	reply, _ := goldenAssistantFromEvents(drainGoldenStream(c.t, stream))
	data, err := json.Marshal(append(c.history, reply))
	must.NoErr(c.t, err)
	c.history = nil
	must.NoErr(c.t, json.Unmarshal(data, &c.history))
	return c.rt.requests[len(c.rt.requests)-1]
}

func historyTool(name, description string) core.ToolSpec {
	return core.ToolSpec{Name: name, Description: description, Schema: map[string]any{
		"type": "object", "properties": map[string]any{"n": map[string]any{"type": "integer", "maximum": int64(9007199254740993)}},
	}}
}

func assertToolHistory(t *testing.T, wire toolHistoryWire, tools string, system ...string) {
	t.Helper()
	if got := wire.toolNames(t); got != tools {
		t.Fatalf("tools = %q, want %q", got, tools)
	}
	got := wire.systemMessages()
	if strings.Join(got, "\n") != strings.Join(system, "\n") {
		t.Fatalf("system messages:\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(system, "\n     "))
	}
	if hasBeta := strings.Contains(wire.betas, anthropicInlineToolsBeta); hasBeta != (len(system) > 0) {
		t.Fatalf("betas = %q with %d system messages", wire.betas, len(system))
	}
}

const (
	historySchema   = `"input_schema":{"type":"object","properties":{"n":{"maximum":9007199254740993,"type":"integer"}}}`
	historyRemoveA  = `{"type":"tool_removal","tool":{"type":"tool_reference","name":"a"}}`
	historyRestoreA = `{"type":"tool_addition","tool":{"type":"tool_reference","name":"a"}}`
	historyEditB    = `{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"b","description":"B2",` + historySchema + `}}}`
	historyAddC     = `{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"c","description":"C",` + historySchema + `}}}`
)

// Tool changes are appended and replayed in place; the tools array never
// changes, so earlier thinking and the prompt cache stay valid.
func TestAnthropicToolChangesKeepToolsArray(t *testing.T) {
	chat := newToolHistoryChat(t, "")
	a, b, b2, c := historyTool("a", "A"), historyTool("b", "B"), historyTool("b", "B2"), historyTool("c", "C")
	first := chat.send(toolHistoryThinking, core.Request{Tools: []core.ToolSpec{a, b}})
	assertToolHistory(t, first, "a=A b=B")

	// Order alone isn't a change.
	assertToolHistory(t, chat.send(toolHistoryThinking, core.Request{Tools: []core.ToolSpec{b, a}}), "a=A b=B")

	change1 := "user>" + historyRemoveA + "," + historyEditB + "," + historyAddC
	// The change is recorded even when the response has no thinking.
	assertToolHistory(t, chat.send(toolHistoryTextOnly, core.Request{Tools: []core.ToolSpec{b2, c}}), "a=A b=B", change1)
	assertToolHistory(t, chat.send(toolHistoryThinking, core.Request{Tools: []core.ToolSpec{b2, c}}), "a=A b=B", change1)

	// A model without the feature gets a plain tools array.
	plain := chat.send(toolHistoryThinking, core.Request{Model: "claude-sonnet-4-6", Tools: []core.ToolSpec{c}})
	assertToolHistory(t, plain, "c=C")

	change2 := "user>" + historyRestoreA
	last := chat.send(toolHistoryThinking, core.Request{Tools: []core.ToolSpec{a, b2, c}})
	assertToolHistory(t, last, "a=A b=B", change1, change2)
	for i := range first.Tools {
		if string(first.Tools[i]) != string(last.Tools[i]) {
			t.Fatalf("tool %d changed:\n%s\n%s", i, first.Tools[i], last.Tools[i])
		}
	}
	if system := last.Messages[len(last.Messages)-1]; system.Role != "system" {
		t.Fatalf("last message role = %q, want the new change", system.Role)
	}
	if user := last.Messages[len(last.Messages)-2]; !strings.Contains(string(user.Content[0]), "cache_control") {
		t.Fatalf("cache breakpoint missing before the change: %s", user.Content[0])
	}
}

// effortHistory renders the top-level effort and each later change as
// "index:level", with a + when the message also changes tools.
func (w toolHistoryWire) effortHistory() string {
	out := []string{w.OutputConfig.Effort}
	for i, m := range w.Messages {
		if m.OutputConfig.Effort == "" {
			continue
		}
		change := fmt.Sprintf("%d:%s", i, m.OutputConfig.Effort)
		if len(m.Content) > 0 {
			change += "+"
		}
		out = append(out, change)
	}
	return strings.Join(out, " ")
}

// Effort changes are appended, so the top-level level and cache prefix hold.
func TestAnthropicEffortChangesKeepTopLevel(t *testing.T) {
	chat := newToolHistoryChat(t, "")
	a, c := historyTool("a", "A"), historyTool("c", "C")
	for i, step := range []struct {
		model, effort string
		tools         []core.ToolSpec
		want          string
	}{
		{effort: "high", tools: []core.ToolSpec{a}, want: "high"},
		{effort: "Low", tools: []core.ToolSpec{a}, want: "high 3:low"},
		{effort: "low", tools: []core.ToolSpec{a}, want: "high 3:low"},
		// No level means the model's default, which has to be named.
		{tools: []core.ToolSpec{a}, want: "high 3:low 8:medium"},
		{effort: "medium", tools: []core.ToolSpec{a}, want: "high 3:low 8:medium"},
		{effort: "max", tools: []core.ToolSpec{a, c}, want: "high 3:low 8:medium 13:max+"},
		// Models without the feature get a plain request.
		{model: "claude-sonnet-4-6", effort: "low", tools: []core.ToolSpec{a}, want: "low"},
		{effort: "max", tools: []core.ToolSpec{a, c}, want: "high 3:low 8:medium 13:max+"},
	} {
		wire := chat.send(toolHistoryTextOnly, core.Request{Model: step.model, ReasoningEffort: step.effort, Tools: step.tools})
		if got := wire.effortHistory(); got != step.want {
			t.Fatalf("step %d: effort = %q, want %q", i, got, step.want)
		}
		if has, want := strings.Contains(wire.betas, anthropicMessageEffortBeta), strings.Contains(step.want, ":"); has != want {
			t.Fatalf("step %d: betas = %q", i, wire.betas)
		}
	}
}

func TestAnthropicDefaultEffortIsNotAChange(t *testing.T) {
	chat := newToolHistoryChat(t, "")
	for i, effort := range []string{"", "medium", ""} {
		if got := chat.send(toolHistoryTextOnly, core.Request{ReasoningEffort: effort}).effortHistory(); got != "" {
			t.Fatalf("step %d: effort = %q, want none", i, got)
		}
	}
	for model, want := range map[string]string{
		"claude-opus-5-5": "medium", "claude-opus-5-6": "medium", "claude-haiku-5-5": "medium", "claude-sonnet-5-6": "medium",
		"claude-sonnet-5-5": "high", "claude-fable-5-2": "high",
	} {
		if got := effectiveAnthropicEffort(model, ""); got != want {
			t.Errorf("default effort for %s = %q, want %q", model, got, want)
		}
	}
}

func TestAnthropicEffortOnGatewayStaysTopLevel(t *testing.T) {
	chat := newToolHistoryChat(t, "https://gateway.example.com")
	chat.send(toolHistoryThinking, core.Request{ReasoningEffort: "high"})
	if got := chat.send(toolHistoryThinking, core.Request{ReasoningEffort: "low"}).effortHistory(); got != "low" {
		t.Fatalf("effort = %q, want low", got)
	}
}

func TestAnthropicToolChangesFromAndToNoTools(t *testing.T) {
	chat := newToolHistoryChat(t, "")
	c := historyTool("c", "C")
	assertToolHistory(t, chat.send(toolHistoryThinking, core.Request{}), "")
	assertToolHistory(t, chat.send(toolHistoryThinking, core.Request{Tools: []core.ToolSpec{c}}), "", "user>"+historyAddC)
	assertToolHistory(t, chat.send(toolHistoryThinking, core.Request{}), "", "user>"+historyAddC,
		`user>{"type":"tool_removal","tool":{"type":"tool_reference","name":"c"}}`)
}

func TestAnthropicToolHistoryStartsOver(t *testing.T) {
	a, c := historyTool("a", "A"), historyTool("c", "C")
	t.Run("compacted history", func(t *testing.T) {
		chat := newToolHistoryChat(t, "")
		chat.send(toolHistoryThinking, core.Request{Tools: []core.ToolSpec{a}})
		chat.send(toolHistoryThinking, core.Request{Tools: []core.ToolSpec{a, c}})
		chat.history = append([]core.Message{core.UserText("summary")}, chat.history[3:]...)
		assertToolHistory(t, chat.send(toolHistoryThinking, core.Request{Tools: []core.ToolSpec{a, c}}), "a=A c=C")
		assertToolHistory(t, chat.send(toolHistoryThinking, core.Request{Tools: []core.ToolSpec{a, c}}), "a=A c=C")
	})
	t.Run("client tool replaced by server tool", func(t *testing.T) {
		chat := newToolHistoryChat(t, "")
		search := historyTool("web_search", "local")
		chat.send(toolHistoryThinking, core.Request{Tools: []core.ToolSpec{search}})
		chat.send(toolHistoryThinking, core.Request{Tools: []core.ToolSpec{search, c}})
		assertToolHistory(t, chat.send(toolHistoryThinking, core.Request{Search: true}), "web_search= web_fetch=")
		assertToolHistory(t, chat.send(toolHistoryThinking, core.Request{Search: true}), "web_search= web_fetch=")
	})
	t.Run("custom gateway", func(t *testing.T) {
		chat := newToolHistoryChat(t, "https://gateway.example.com")
		chat.send(toolHistoryThinking, core.Request{Tools: []core.ToolSpec{a}})
		assertToolHistory(t, chat.send(toolHistoryThinking, core.Request{Tools: []core.ToolSpec{c}}), "c=C")
	})
}
