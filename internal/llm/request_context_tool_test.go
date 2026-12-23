package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
)

type requestContextTestTool struct {
	prepareCalls int
	prepareErr   error
}

func (t *requestContextTestTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "state_tool", Schema: map[string]any{"type": "object"}}
}
func (t *requestContextTestTool) Execute(context.Context, json.RawMessage) (core.ToolOutput, error) {
	return core.TextOutput("ok"), nil
}
func (t *requestContextTestTool) Preview(json.RawMessage) string { return "" }
func (t *requestContextTestTool) PrepareRequestContext(_ context.Context, req *core.Request) error {
	t.prepareCalls++
	if t.prepareErr == nil {
		req.TurnContext.Plan = "restored state"
	}
	return t.prepareErr
}

func drainContextTestStream(t *testing.T, stream core.Stream) {
	t.Helper()
	defer stream.Close()
	for {
		_, err := stream.Recv()
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestRequestContextToolUsesFinalCapabilityGates(t *testing.T) {
	t.Run("available and callable", func(t *testing.T) {
		provider := mockprovider.NewMockProvider("mock").AddTextResponse("done")
		tool := &requestContextTestTool{}
		engine := engine.NewEngine(provider, nil)
		engine.RegisterTool(tool)
		stream, err := engine.Stream(context.Background(), core.Request{Messages: []core.Message{core.UserText("work")}, Tools: []core.ToolSpec{tool.Spec()}})
		if err != nil {
			t.Fatal(err)
		}
		drainContextTestStream(t, stream)
		if tool.prepareCalls != 1 {
			t.Fatalf("prepare calls = %d", tool.prepareCalls)
		}
		requests := provider.RecordedRequests()
		if len(requests) != 1 || len(requests[0].Messages) != 2 || core.MessageText(requests[0].Messages[0]) != "restored state" {
			t.Fatalf("provider request missing restored state: %#v", requests)
		}
		if saved := requests[0].ProviderConversation.Messages; len(saved) != 1 || core.MessageText(saved[0]) != "work" {
			t.Fatalf("durable conversation = %#v, want only the prompt", saved)
		}
	})

	t.Run("filtered unavailable", func(t *testing.T) {
		provider := mockprovider.NewMockProvider("mock").AddTextResponse("done")
		tool := &requestContextTestTool{}
		engine := engine.NewEngine(provider, nil)
		engine.RegisterTool(tool)
		engine.SetAllowedToolsFilter([]string{})
		stream, err := engine.Stream(context.Background(), core.Request{Messages: []core.Message{core.UserText("work")}, Tools: []core.ToolSpec{tool.Spec()}})
		if err != nil {
			t.Fatal(err)
		}
		drainContextTestStream(t, stream)
		if tool.prepareCalls != 0 {
			t.Fatalf("prepare calls = %d, want 0", tool.prepareCalls)
		}
	})

	t.Run("provider cannot call tools", func(t *testing.T) {
		provider := mockprovider.NewMockProvider("mock").WithCapabilities(core.Capabilities{}).AddTextResponse("done")
		tool := &requestContextTestTool{}
		engine := engine.NewEngine(provider, nil)
		engine.RegisterTool(tool)
		stream, err := engine.Stream(context.Background(), core.Request{Messages: []core.Message{core.UserText("work")}, Tools: []core.ToolSpec{tool.Spec()}})
		if err != nil {
			t.Fatal(err)
		}
		drainContextTestStream(t, stream)
		if tool.prepareCalls != 0 {
			t.Fatalf("prepare calls = %d, want 0", tool.prepareCalls)
		}
	})
}

func TestRequestContextFailureDoesNotBlockStream(t *testing.T) {
	provider := mockprovider.NewMockProvider("mock").AddTextResponse("done")
	tool := &requestContextTestTool{prepareErr: errors.New("state store unavailable")}
	engine := engine.NewEngine(provider, nil)
	engine.RegisterTool(tool)

	stream, err := engine.Stream(context.Background(), core.Request{
		Messages: []core.Message{core.UserText("work")},
		Tools:    []core.ToolSpec{tool.Spec()},
	})
	if err != nil {
		t.Fatalf("Stream returned optional context error: %v", err)
	}
	drainContextTestStream(t, stream)
	requests := provider.RecordedRequests()
	if len(requests) != 1 || len(requests[0].Messages) != 1 || core.MessageText(requests[0].Messages[0]) != "work" {
		t.Fatalf("provider request = %#v, want original messages without restoration", requests)
	}
}
