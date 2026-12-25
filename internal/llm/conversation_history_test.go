package llm_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
	"github.com/term-llm/term-llm/internal/openaiapi"
	"github.com/term-llm/term-llm/internal/testutil"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type finishingTool struct{ *testutil.MockTool }

func (finishingTool) IsFinishingTool() bool { return true }

// The engine sometimes tells the model how to go on, which no host saves.
func TestEnginePromptsAreNotHistory(t *testing.T) {
	for _, tc := range []struct {
		name     string
		inline   bool
		maxTurns int
		tool     func(*testutil.Conversation) core.Tool
	}{
		{"last turn", false, 2, func(*testutil.Conversation) core.Tool {
			return testutil.NewMockTool("work", "done")
		}},
		{"rejected finish", true, 10, func(*testutil.Conversation) core.Tool {
			tool := testutil.NewMockTool("work", "")
			tool.ExecuteFn = func(context.Context, json.RawMessage) (core.ToolOutput, error) {
				return core.ToolOutput{}, errors.New("rejected")
			}
			return finishingTool{tool}
		}},
		{"new tool", true, 10, func(c *testutil.Conversation) core.Tool {
			tool := testutil.NewMockTool("work", "")
			tool.ExecuteFn = func(context.Context, json.RawMessage) (core.ToolOutput, error) {
				c.AddDynamicTool(testutil.NewMockTool("fresh", ""))
				return core.TextOutput("done"), nil
			}
			return tool
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testutil.NewConversation(t, core.Capabilities{ToolCalls: true, InlineToolLoop: tc.inline})
			must.NoErr(t, c.RegisterTool(tc.tool(c)))
			c.Request.MaxTurns = tc.maxTurns
			call := core.ToolCall{ID: "call", Name: "work", Arguments: json.RawMessage(`{}`)}
			c.Provider.AddTurn(mockprovider.MockTurn{ToolCalls: []core.ToolCall{call}, InlineTools: tc.inline}).AddTextResponse("one").AddTextResponse("two")
			requests := c.Send(core.UserText("first"))
			if len(requests) != 2 || !requests[1].Messages[len(requests[1].Messages)-1].RequestOnly {
				t.Fatalf("the engine didn't add its prompt: %q", testutil.MessageTexts(requests[len(requests)-1].Messages))
			}
			c.Send(core.UserText("second"))
		})
	}
}

func TestFirstImageOnTextOnlyModelKeepsHistory(t *testing.T) {
	c := testutil.NewConversation(t, core.Capabilities{ToolCalls: true}, testutil.NewMockTool("view_image", ""))
	c.SetIndirectVision(true)
	image := core.UserText("look")
	image.Parts = append(image.Parts, core.Part{Type: core.PartImage, ImagePath: "/tmp/a.png"})
	var last core.Request
	for _, message := range []core.Message{core.UserText("first"), image, core.UserText("third")} {
		c.Provider.AddTextResponse("ok")
		last = c.Send(message)[0]
	}
	texts := testutil.MessageTexts(last.Messages)
	i := slices.IndexFunc(texts, func(text string) bool { return strings.Contains(text, "represented as local file-path references") })
	if i < 0 || !strings.HasPrefix(texts[i+1], "user: look") {
		t.Fatalf("the model wasn't told about images with the first one: %q", texts)
	}
}

// The model writes a brief during a soft compaction and then continues from it.
func TestAnthropicRequestsKeepCachedPrefixAfterSoftCompaction(t *testing.T) {
	c := newAnthropicChat(t, "soft-compaction",
		anthropicText,
		func() map[string]any { return map[string]any{"type": "text", "text": "The brief."} },
		anthropicToolUse("toolu_1", "work", map[string]any{}),
		anthropicText,
		anthropicText,
	)
	c.register(testutil.NewMockTool("work", "done"))
	c.SetCompaction(20_000, softCompaction())
	c.SetCompactionCallback(func(_ context.Context, result *engine.CompactionResult) error {
		c.history = slices.Clone(result.NewMessages)
		return nil
	})
	c.say("first")
	c.history = append(c.history, core.UserText(strings.Repeat("old words ", 6700)), core.AssistantText("noted"))
	c.say("do the work")
	c.say("next")

	if got := c.messagesWith(2, "The brief."); len(got) != 1 {
		t.Fatalf("the conversation wasn't compacted: %q", got)
	}
	c.requests, c.replies = c.requests[2:], c.replies[2:]
	c.checkPrefixes()
}

// softCompaction starts one at 70% of the limit.
func softCompaction() engine.CompactionConfig {
	config := engine.DefaultCompactionConfig()
	config.SoftThresholdRatio, config.HardThresholdRatio = .7, .95
	return config
}

// terminalTool tells the model how to use a shared terminal while there is one.
type terminalTool struct {
	*testutil.MockTool
	instructions string
}

func (t *terminalTool) PrepareRequestContext(_ context.Context, req *core.Request) error {
	req.TurnContext.Terminal = t.instructions
	return nil
}

// responsesChat is a conversation that the Responses API keeps on its side. It
// gets only what is new.
type responsesChat struct {
	*testutil.Conversation
	sent  []string                                     // the previous response's ID and the messages of the last request
	reply func(w http.ResponseWriter, r *http.Request) // to the next request, instead of "ok"
}

func newResponsesChat(t *testing.T, tools ...core.Tool) *responsesChat {
	t.Helper()
	c := &responsesChat{}
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			PreviousResponseID string `json:"previous_response_id"`
			Input              []struct {
				Role    string
				Content any
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		c.sent = []string{body.PreviousResponseID}
		for _, item := range body.Input {
			c.sent = append(c.sent, fmt.Sprintf("%s: %v", item.Role, item.Content))
		}
		requests++
		if reply := c.reply; reply != nil {
			c.reply = nil
			reply(w, r)
			return
		}
		responsesEvents(w, responsesText, fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%d"}}`, requests))
	}))
	t.Cleanup(server.Close)
	provider := responsesproviders.NewOpenAIProviderWithOptions("key", "gpt-5.4", responsesproviders.OpenAIProviderOptions{Endpoint: openaiapi.Endpoint{BaseURL: server.URL}})
	c.Conversation = testutil.NewConversationWithProvider(t, provider, tools...)
	return c
}

const responsesText = `{"type":"response.output_text.delta","delta":"ok"}`

func responsesEvents(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, event := range events {
		fmt.Fprintf(w, "data: %s\n\n", event)
	}
	w.(http.Flusher).Flush()
}

func (c *responsesChat) checkSent(t *testing.T, want ...string) {
	t.Helper()
	if !slices.EqualFunc(c.sent, want, strings.HasPrefix) {
		t.Fatalf("sent %q, want %q", c.sent, want)
	}
}

// What the model should know with a message is new too.
func TestResponsesContinuationSendsNewContext(t *testing.T) {
	terminal := &terminalTool{MockTool: testutil.NewMockTool("shell", "")}
	c := newResponsesChat(t, terminal)
	c.Send(core.UserText("first"))
	terminal.instructions = "shared"
	c.Send(core.UserText("second"))
	c.checkSent(t, "resp_1", "developer: shared", "user: second")
	c.Send(core.UserText("third"))
	c.checkSent(t, "resp_2", "user: third")
	terminal.instructions = ""
	c.Send(core.UserText("fourth"))
	c.checkSent(t, "resp_3", "developer: The shared terminal is closed.", "user: fourth")
}

// The server doesn't have a turn that didn't finish.
func TestResponsesContinuationAfterUnfinishedTurn(t *testing.T) {
	everything := []string{"", "developer: system", "user: first", "assistant: ok", "user: second", "assistant: ok", "user: third"}
	for _, tc := range []struct {
		name  string
		reply func(w http.ResponseWriter, r *http.Request)
		want  []string
	}{
		{"rejected", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"error":{"message":"no"}}`, http.StatusBadRequest)
		}, []string{"resp_1", "user: second", "user: third"}},
		{"interrupted", func(w http.ResponseWriter, r *http.Request) {
			responsesEvents(w, responsesText)
			<-r.Context().Done()
		}, everything},
		{"cut short", func(w http.ResponseWriter, _ *http.Request) {
			responsesEvents(w, responsesText, `{"type":"response.incomplete","response":{"id":"resp_2","incomplete_details":{"reason":"content_filter"}}}`)
		}, everything},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newResponsesChat(t)
			c.Send(core.UserText("first"))

			ctx, interrupt := context.WithCancel(t.Context())
			defer interrupt()
			c.reply = tc.reply
			c.Request.Messages = append(c.Request.Messages, core.UserText("second"))
			stream, err := c.Stream(ctx, c.Request)
			must.NoErr(t, err)
			defer stream.Close()
			for err == nil {
				var event core.Event
				event, err = stream.Recv()
				switch event.Type {
				case core.EventTextDelta: // The host keeps what it got.
					c.Request.Messages = append(c.Request.Messages, core.AssistantText(event.Text))
					if tc.name == "interrupted" {
						interrupt()
					}
				case core.EventError:
					err = event.Err
				}
			}
			if errors.Is(err, io.EOF) {
				t.Fatal("the turn finished")
			}

			c.Send(core.UserText("third"))
			c.checkSent(t, tc.want...)
		})
	}
}
