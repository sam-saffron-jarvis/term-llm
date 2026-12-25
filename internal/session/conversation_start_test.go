package session

import (
	"context"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestConversationStartSurvivesPersistenceAndCompactionBoundary(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: "conversation-start", Provider: "mock", Model: "mock", CreatedAt: time.Now(), UpdatedAt: time.Now(), CompactionSeq: -1}
	must.NoErr(t, store.Create(ctx, sess))
	start := llm.ConversationStartMessage(time.Date(2026, time.September, 9, 13, 42, 0, 0, time.FixedZone("AEST", 10*60*60)))
	platform := llm.PlatformContextMessage("web context")
	for _, message := range []core.Message{core.SystemText("system"), platform, start, core.UserText("question"), core.AssistantText("answer")} {
		must.NoErr(t, store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, message, -1)))
	}

	provider := mockprovider.NewMockProvider("mock").AddTextResponse("continue")
	result, err := llm.SoftCompact(ctx, provider, "mock", "rebuilt system", []core.Message{core.SystemText("system"), platform, start, core.UserText("question"), core.AssistantText("answer")}, engine.CompactionConfig{})
	must.NoErr(t, err)
	if _, _, refreshed, err := ApplyCompaction(ctx, store, sess, nil, result); err != nil {
		t.Fatal(err)
	} else if refreshed != nil {
		sess = refreshed
	}
	active, err := LoadActiveMessages(ctx, store, sess)
	must.NoErr(t, err)
	startCount, platformCount := 0, 0
	for i := range active {
		message := active[i].ToLLMMessage()
		if llm.IsConversationStartMessage(message) {
			startCount++
		}
		if llm.IsPlatformContextMessage(message) {
			platformCount++
		}
	}
	if startCount != 1 || platformCount != 1 {
		t.Fatalf("active durable context counts = (start %d, platform %d), want (1, 1); messages = %#v", startCount, platformCount, active)
	}
}
