package ask

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/cachewarm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/ui"
)

type keepaliveProvider struct{ *mockprovider.MockProvider }

func (p keepaliveProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	if capture := core.PromptWarmCapture(ctx); capture != nil {
		capture(core.PromptWarm{Model: "wire", Started: time.Now(), Interval: time.Minute, DefaultOn: true, Send: func(context.Context) (core.Usage, error) {
			return core.Usage{CachedInputTokens: 5000}, nil
		}})
	}
	return p.MockProvider.Stream(ctx, req)
}

type inspectingTool struct{ run func() }

func (inspectingTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "slow", Schema: map[string]any{"type": "object"}}
}
func (inspectingTool) Preview(json.RawMessage) string { return "" }
func (i inspectingTool) Execute(context.Context, json.RawMessage) (core.ToolOutput, error) {
	i.run()
	return core.TextOutput("done"), nil
}

func TestInspectorShowsTheKeepaliveDuringAndAfterARun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, err := session.NewStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		sess := &session.Session{ID: "chat", Provider: "mock", Model: "mock"}
		if err := store.Create(t.Context(), sess); err != nil {
			t.Fatal(err)
		}
		if err := store.AddMessage(t.Context(), "chat", session.NewMessage("chat", core.UserText("go"), -1)); err != nil {
			t.Fatal(err)
		}
		provider := keepaliveProvider{mockprovider.NewMockProvider("mock")}
		provider.AddToolCall("1", "slow", map[string]any{}).AddTextResponse("finished")
		eng := engine.NewEngine(provider, nil)
		check := func(want ...string) {
			t.Helper()
			model := newSessionStreamModel(&config.Config{}, eng, store, sess, nil)
			updated, _ := model.Update(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
			view := ui.StripANSI(updated.(askStreamModel).View().Content)
			for _, want := range want {
				if !strings.Contains(view, want) {
					t.Errorf("no %q in\n%s", want, view)
				}
			}
		}
		tool := inspectingTool{func() {
			time.Sleep(90 * time.Second)
			check("Waiting for tools", "1 of at most 3")
		}}
		eng.RegisterTool(tool)
		eng.SetSessionRecords(session.EngineRecords(store))
		eng.SetCacheKeepalive(func(string) cachewarm.Settings { return cachewarm.Settings{} })
		stream, err := eng.Stream(t.Context(), core.Request{SessionID: "chat", MaxTurns: 5, Tools: []core.ToolSpec{tool.Spec()}, Messages: []core.Message{core.UserText("go")}})
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		for err == nil {
			_, err = stream.Recv()
		}
		check("No active timer here", "1 of at most 3 requests with wire")
	})
}
