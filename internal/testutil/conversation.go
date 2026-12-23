package testutil

import (
	"context"
	"io"
	"reflect"
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
)

// Conversation is a chat with a host that saves what the engine's callbacks give
// it and can't repeat anything else. Send checks every request with
// CheckRequestHistory.
type Conversation struct {
	*engine.Engine
	Provider *mockprovider.MockProvider // nil when the test brought its own
	Request  core.Request               // what Send starts with; its Messages are the saved ones

	t *testing.T
}

func NewConversation(t *testing.T, capabilities core.Capabilities, tools ...core.Tool) *Conversation {
	t.Helper()
	provider := mockprovider.NewMockProvider("mock").WithCapabilities(capabilities)
	c := NewConversationWithProvider(t, provider, tools...)
	c.Provider = provider
	return c
}

// NewConversationWithProvider leaves checking the requests to the test.
func NewConversationWithProvider(t *testing.T, provider core.Provider, tools ...core.Tool) *Conversation {
	t.Helper()
	c := &Conversation{Engine: engine.NewEngine(provider, nil), t: t}
	c.Request = core.Request{SessionID: "session", MaxTurns: 10, Messages: []core.Message{core.SystemText("system")}}
	for _, tool := range tools {
		if err := c.RegisterTool(tool); err != nil {
			t.Fatal(err)
		}
	}
	c.SetTurnCompletedCallback(func(_ context.Context, _ int, messages []core.Message, _ core.TurnMetrics) error {
		c.Request.Messages = append(c.Request.Messages, messages...)
		return nil
	})
	c.SetCompactionCallback(func(_ context.Context, result *engine.CompactionResult) error {
		c.Request.Messages, c.Request.CacheRoutingID = slices.Clone(result.NewMessages), result.EnsureCacheRoutingID()
		return nil
	})
	return c
}

// Send adds message to the conversation and returns the requests it took to
// answer it.
func (c *Conversation) Send(message core.Message) []core.Request {
	c.t.Helper()
	sent := len(c.requests())
	c.Request.Messages = append(c.Request.Messages, message)
	req := c.Request
	req.Messages, req.Tools = slices.Clone(req.Messages), c.Tools().AllSpecs()
	stream, err := c.Stream(c.t.Context(), req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer stream.Close()
	for {
		event, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err == nil && event.Type == core.EventError {
			err = event.Err
		}
		if err != nil {
			c.t.Fatalf("%q: %v", core.MessageText(message), err)
		}
	}
	requests := c.requests()
	CheckRequestHistory(c.t, requests[max(sent-1, 0):])
	return requests[sent:]
}

func (c *Conversation) requests() []core.Request {
	if c.Provider == nil {
		return nil
	}
	return c.Provider.RecordedRequests()
}

// CheckRequestHistory fails the test when one of a conversation's requests
// changes what the one before sent, unless a compaction came between them.
// Native sessions resume by the number and fingerprint of the saved messages,
// and other providers cache requests by prefix.
func CheckRequestHistory(t *testing.T, requests []core.Request) {
	t.Helper()
	check := func(i int, kind string, before, after []core.Message) {
		t.Helper()
		if !reflect.DeepEqual(before, after[:min(len(before), len(after))]) {
			t.Errorf("request %d changed %s messages already sent:\n before %q\n after  %q", i, kind, MessageTexts(before), MessageTexts(after))
		}
	}
	for i := 1; i < len(requests); i++ {
		if before, after := requests[i-1], requests[i]; before.CacheRoutingID == after.CacheRoutingID {
			check(i, "saved", before.ProviderConversation.Messages, after.ProviderConversation.Messages)
			_, trailing := core.SentMessages(before.Messages) // the engine's own prompts are for one request
			check(i, "all", before.Messages[:len(before.Messages)-len(trailing)], after.Messages)
		}
	}
}

// MessageTexts describes messages for test failures.
func MessageTexts(messages []core.Message) []string {
	texts := make([]string, len(messages))
	for i, message := range messages {
		texts[i] = string(message.Role) + ": " + core.PromptExcerpt(core.MessageText(message)+core.CollectToolResultText(message.Parts))
	}
	return texts
}
