package chat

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

type noUsageStore struct {
	session.Store
	t *testing.T
}

func (s noUsageStore) UpdateMetrics(context.Context, string, int, int, int, int, int, int) error {
	s.t.Error("the engine already recorded this usage")
	return nil
}

func TestCacheWarmingShowsInLiveStatsWithoutBeingStoredTwice(t *testing.T) {
	m := newTestChatModel(false)
	m.stats = ui.NewSessionStats()
	m.store = noUsageStore{m.store, t}
	m.sess = &session.Session{ID: "chat", CachedInputTokens: 100}
	_, _ = m.Update(streamEventMsg{event: ui.CacheKeepaliveEvent("warm-model", core.Usage{InputTokens: 10, OutputTokens: 16, CachedInputTokens: 9000})})

	if m.stats.InputTokens != 10 || m.stats.OutputTokens != 16 || m.stats.CachedInputTokens != 9000 || m.stats.LLMCallCount != 0 {
		t.Errorf("stats = %+v", m.stats)
	}
	if m.sess.InputTokens != 10 || m.sess.CachedInputTokens != 9100 || m.sess.LLMTurns != 0 {
		t.Errorf("session = %+v", m.sess)
	}
	if calls, _ := m.stats.UsageCalls(); len(calls) != 1 || calls[0].Model != "warm-model" || calls[0].Kind() != "cache_keepalive" {
		t.Errorf("calls = %+v", calls)
	}
}

// minuteCacheProvider offers to warm every prompt after a minute.
type minuteCacheProvider struct{ *mockprovider.MockProvider }

func (p minuteCacheProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	if capture := core.PromptWarmCapture(ctx); capture != nil {
		capture(core.PromptWarm{Started: time.Now(), Interval: time.Minute, Send: func(context.Context) (core.Usage, error) {
			return core.Usage{InputTokens: 10, CachedInputTokens: 9000}, nil
		}})
	}
	return p.MockProvider.Stream(ctx, req)
}

type slowTool struct{}

func (slowTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "slow", Schema: map[string]any{"type": "object"}}
}
func (slowTool) Preview(json.RawMessage) string { return "" }
func (slowTool) Execute(context.Context, json.RawMessage) (core.ToolOutput, error) {
	time.Sleep(200 * time.Second)
	return core.TextOutput("done"), nil
}

func newStoredTestChatModel(store session.Store, sess *session.Session) *Model {
	provider := mockprovider.NewMockProvider("mock")
	cfg := &config.Config{DefaultProvider: "mock", Chat: config.ChatConfig{TerminalTitle: string(TerminalTitleOff)}}
	return New(cfg, provider, engine.NewEngine(provider, nil), "mock", "mock-model", nil, 20, false, false, false, nil, "", "", false, "",
		store, sess, true, nil, false, false, "", "", false)
}

// mainRunViewer applies a run's events to its model.
type mainRunViewer struct {
	*Model
	listening chan tea.Msg // of a listener still waiting for the next event
}

// drain applies everything that can be received without waiting.
func (v *mainRunViewer) drain() {
	for {
		if v.listening == nil {
			listening, listen := make(chan tea.Msg, 1), v.listenForMainRunEvents()
			go func() { listening <- listen() }()
			v.listening = listening
		}
		synctest.Wait()
		select {
		case msg := <-v.listening:
			v.listening = nil
			_, _ = v.Update(msg)
		default:
			return
		}
	}
}

// A model built on the way back to a running session is seeded from the
// database, which has the warming requests made in the meantime. After a failed
// switch the old model returns, which has yet to hear about them.
func TestReturningToARunCountsCacheWarmingOnce(t *testing.T) {
	t.Run("new model", func(t *testing.T) { testReturningToARun(t, true) })
	t.Run("same model", func(t *testing.T) { testReturningToARun(t, false) })
}

func testReturningToARun(t *testing.T, rebuild bool) {
	synctest.Test(t, func(t *testing.T) {
		store, err := session.NewStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		if err := store.Create(t.Context(), &session.Session{ID: "chat", Provider: "mock", Model: "mock-model"}); err != nil {
			t.Fatal(err)
		}
		manager := NewMainRunManager(t.Context())
		defer manager.Close(time.Second)
		// open builds a model from the stored session, as a session switch does.
		open := func() *mainRunViewer {
			sess, err := store.Get(t.Context(), "chat")
			if err != nil {
				t.Fatal(err)
			}
			m := newStoredTestChatModel(store, sess)
			m.SetMainRunManager(manager)
			return &mainRunViewer{Model: m}
		}
		check := func(m *mainRunViewer, when string, requests int) {
			t.Helper()
			stored, err := store.Get(t.Context(), "chat")
			if err != nil {
				t.Fatal(err)
			}
			if want := requests * 9000; stored.CachedInputTokens != want || m.stats.CachedInputTokens != want || m.sess.CachedInputTokens != want {
				t.Errorf("%s: stored %d, shown %d, session %d cached tokens, want %d", when, stored.CachedInputTokens, m.stats.CachedInputTokens, m.sess.CachedInputTokens, want)
			}
		}

		provider := minuteCacheProvider{mockprovider.NewMockProvider("mock")}
		provider.AddToolCall("1", "slow", map[string]any{}).AddTextResponse("finished")
		eng := engine.NewEngine(provider, nil)
		eng.RegisterTool(slowTool{})
		eng.SetSessionRecords(session.EngineRecords(store))
		eng.SetCacheKeepalive(func(string) cachewarm.Settings { return cachewarm.Settings{Enabled: new(true)} })
		first := open()
		first.streaming = true
		first.mainRunViewComplete = true
		if _, err := manager.Start("chat", MainRunExecution{Engine: eng, Execute: func(ctx context.Context, emit func(ui.StreamEvent)) error {
			stream, err := eng.Stream(ctx, core.Request{
				SessionID: "chat", Model: "mock-model", MaxTurns: 5,
				Messages: []core.Message{core.UserText("go")}, Tools: []core.ToolSpec{slowTool{}.Spec()},
			})
			if err != nil {
				return err
			}
			defer stream.Close()
			adapter := ui.NewStreamAdapter(10)
			go adapter.ProcessStream(ctx, stream)
			for event := range adapter.Events() {
				emit(event)
			}
			return nil
		}}); err != nil {
			t.Fatal(err)
		}
		first.attachMainRun("chat")

		time.Sleep(90 * time.Second)
		first.drain()
		check(first, "before leaving", 1)
		first.detachMainRun()

		time.Sleep(40 * time.Second)
		second := first
		if rebuild {
			second = open()
			_ = second.Init()
		} else {
			second.listening = nil // its subscription has ended
			second.attachMainRun("chat")
		}
		if len(second.mainRunReplay) == 0 {
			t.Fatal("nothing to replay")
		}
		second.drain()
		check(second, "after returning", 2)
		// The timer belongs to the engine of the run, not to the model's own.
		_, _ = second.ExecuteCommand("/cache stats")
		if view := ui.StripANSI(second.View().Content); !strings.Contains(view, "Waiting for tools") || !strings.Contains(view, "2 of at most 3") {
			t.Errorf("after returning, /cache stats shows\n%s", view)
		}
		second.inspectorMode, second.inspectorModel = false, nil

		time.Sleep(60 * time.Second)
		second.drain()
		check(second, "while watching again", 3)
		second.detachMainRun()
		time.Sleep(time.Minute)
	})
}
