package session

import (
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestPromptWarmUsageIsRecordedApartFromTurns(t *testing.T) {
	store := newTestStore(t)
	must.NoErr(t, store.Create(t.Context(), &Session{ID: "chat", Provider: "anthropic", Model: "claude-opus-5-6"}))
	recorder, ok := EngineRecords(store).(core.PromptWarmRecorder)
	if !ok {
		t.Fatal("session records can't account for warming requests")
	}
	for range 2 {
		must.NoErr(t, recorder.RecordPromptWarm(t.Context(), "chat", "claude-opus-5-6", core.Usage{InputTokens: 10, CachedInputTokens: 6000, CacheWriteTokens: 5}))
	}
	rows, err := store.ListModelUsage(t.Context(), "chat")
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	if row := rows[0]; row.Kind != ModelUsageCacheKeepalive || row.InputTokens != 20 || row.CachedInputTokens != 12_000 || row.CacheWriteTokens != 10 || row.LLMTurns != 0 {
		t.Errorf("row = %+v", row)
	}
	sess, err := store.Get(t.Context(), "chat")
	must.NoErr(t, err)
	if sess.InputTokens != 20 || sess.CachedInputTokens != 12_000 || sess.LLMTurns != 0 || sess.ToolCalls != 0 {
		t.Errorf("session totals = %+v", sess)
	}
}
