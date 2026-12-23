package chat

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
)

type cacheLifetimeProvider struct {
	*mockprovider.MockProvider
	extended chan bool
}

func (p *cacheLifetimeProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	p.extended <- core.UseExtendedPromptCache(ctx, req)
	return p.MockProvider.Stream(ctx, req)
}

func TestCacheCommandAppliesToTheNextTurn(t *testing.T) {
	store, err := session.NewStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m := newTestChatModel(false)
	m.store = store
	m.sess = &session.Session{ID: "chat", Provider: "mock", Model: "mock-model", Mode: session.ModeChat}
	if err := store.Create(t.Context(), m.sess); err != nil {
		t.Fatal(err)
	}

	run := func(input, want string) {
		t.Helper()
		if !isStreamingLocalSlashCommand(input) {
			t.Fatalf("%q isn't available during a turn", input)
		}
		_, _ = m.ExecuteCommand(input)
		if !strings.Contains(m.footerMessage, want) {
			t.Fatalf("%s footer = %q, want %q", input, m.footerMessage, want)
		}
	}
	run("/cache 1h", "only applies to Claude")

	mock := mockprovider.NewMockProvider("mock").WithCapabilities(core.Capabilities{ToolCalls: true, ExtendedPromptCache: true})
	provider := &cacheLifetimeProvider{MockProvider: mock.AddTextResponse("answer"), extended: make(chan bool, 4)}
	m.provider = provider
	m.engine = engine.NewEngine(provider, nil)
	run("/cache", "auto (now 5 minutes")
	run("/cache 2h", "Usage: /cache")
	run("/cache 1h", "set to 1 hour")

	go m.startStream("hello")()
	select {
	case extended := <-provider.extended:
		if !extended {
			t.Fatal("turn ignored /cache 1h")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no provider request")
	}
}

// The statistics concern every provider, and most of all a running tool.
func TestCacheStatsOpensInspect(t *testing.T) {
	store, err := session.NewStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m := newTestChatModel(false)
	m.store = store
	m.sess = &session.Session{ID: "chat", Provider: "mock", Model: "mock-model", Mode: session.ModeChat}
	if err := store.Create(t.Context(), m.sess); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		m.inspectorMode, m.inspectorModel, m.footerMessage = false, nil, ""
		if !isStreamingLocalSlashCommand("/cache stats") {
			t.Fatal("not available during a turn")
		}
		_, cmd := m.ExecuteCommand("/cache stats")
		if !m.inspectorMode || cmd != nil || m.footerMessage != "" {
			t.Fatalf("inspector = %v, footer %q", m.inspectorMode, m.footerMessage)
		}
		if view := m.View().Content; !strings.Contains(view, "Prompt Cache Keepalive") || !strings.Contains(view, want) {
			t.Fatalf("no %q in\n%s", want, view)
		}
	}
	check("No keepalives recorded")
	record := `{"session_id":"chat","requests":2,"spent_usd":0.05,"last":{"started":"2026-12-23T10:00:00Z","model":"gpt-6-luna","interval":270000000000,"requests":2,"max_requests":3,"spent_usd":0.05,"stopped":"tools_finished"}}`
	if err := session.EngineRecords(store).SaveSessionRecord(t.Context(), "chat", "prompt_cache_keepalive", []byte(record)); err != nil {
		t.Fatal(err)
	}
	m.streaming = true
	check("2 of at most 3")
	if len(m.messages) != 0 || !m.streaming {
		t.Error("the command changed the conversation")
	}
}
