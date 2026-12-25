package livecontrol

import (
	"context"
	"testing"

	"github.com/term-llm/term-llm/internal/live"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/tools"
)

type controlHost struct {
	provider        core.Provider
	selected        string
	authorized      string
	modelAuthorized string
	directory       bool
	modelControl    LiveModelControlFunc
}

func (h *controlHost) ControlProvider(_ context.Context, id string) (core.Provider, error) {
	h.selected = id
	return h.provider, nil
}
func (h *controlHost) ControlAuthority(ctx context.Context, id string) context.Context {
	h.authorized = id
	ctx = core.ContextWithSessionID(ctx, id)
	if h.modelControl != nil {
		ctx = ContextWithLiveModels(ctx, id, h.modelControl)
	}
	return tools.ContextWithSessionDirectory(ctx, id, func(context.Context, tools.SessionDirectoryQuery) ([]tools.SessionDirectoryEntry, error) {
		h.directory = true
		return nil, nil
	})
}
func (h *controlHost) ModelAuthority(ctx context.Context, id string) context.Context {
	h.modelAuthorized = id
	ctx = core.ContextWithSessionID(ctx, id)
	if h.modelControl != nil {
		return ContextWithLiveModels(ctx, id, h.modelControl)
	}
	return ctx
}
func (*controlHost) ControlBindingLabel(context.Context, string) string {
	return "#42 current conversation"
}

func TestExecutorUsesCallScopedHostAuthority(t *testing.T) {
	provider := mockprovider.NewMockProvider("control").AddToolCall("directory", tools.SessionDirectoryToolName, map[string]any{}).AddTextResponse("Nothing is running.")
	host := &controlHost{provider: provider}
	result, err := NewExecutor(host).Run(context.Background(), "chat", live.RouteRequest{Input: "list my sessions"})
	if err != nil || !result.Handled || result.Answer != "Nothing is running." || !host.directory || host.selected != "chat" || host.authorized != "chat" {
		t.Fatalf("result = %+v, %v, host = %+v", result, err, host)
	}
	for _, request := range provider.RecordedRequests() {
		if !request.Ephemeral || request.SessionID != "chat" || request.MaxTurns != MaxTurns || !request.DisableExternalWebFetch {
			t.Fatalf("control turn leaked chat execution state: %+v", request)
		}
	}
}

func TestExecutorHandsOffWithoutAnotherProviderTurn(t *testing.T) {
	provider := mockprovider.NewMockProvider("control").AddToolCall("handoff", PassToWorkspaceToolName, map[string]any{"request": "run tests"})
	result, err := NewExecutor(&controlHost{provider: provider}).Run(context.Background(), "chat", live.RouteRequest{Input: "please run tests"})
	if err != nil || result.Handled || result.Input != "run tests" || len(provider.RecordedRequests()) != 1 {
		t.Fatalf("handoff = %+v, %v, requests = %d", result, err, len(provider.RecordedRequests()))
	}
}
