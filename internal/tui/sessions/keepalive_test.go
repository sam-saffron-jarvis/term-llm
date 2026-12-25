package sessions

import (
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/ui"
)

func TestInspectorShowsSavedKeepalives(t *testing.T) {
	store := sessiontest.New(t)
	must.NoErr(t, store.Create(t.Context(), &session.Session{ID: "chat", Provider: "mock", Model: "mock"}))
	record := `{"session_id":"chat","requests":2,"spent_usd":0.05,"last":{"started":"2026-12-23T10:00:00Z","model":"claude-opus-5-6","interval":270000000000,"requests":2,"max_requests":6,"spent_usd":0.05,"stopped":"limit"}}`
	must.NoErr(t, session.EngineRecords(store).SaveSessionRecord(t.Context(), "chat", "prompt_cache_keepalive", []byte(record)))
	m := New(store, 100, 40, nil)
	_, _ = m.openInspector("chat")
	view := ui.StripANSI(m.inspector.View().Content)
	for _, want := range []string{"No active timer here", "2 of at most 6 requests with claude-opus-5-6, every 4m30s"} {
		if !strings.Contains(view, want) {
			t.Errorf("no %q in\n%s", want, view)
		}
	}
}
