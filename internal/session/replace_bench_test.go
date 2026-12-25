package session

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func BenchmarkSQLiteStoreReplaceMessagesLargeSnapshot(b *testing.B) {
	ctx := context.Background()
	store := newTestStore(b)

	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	if err := store.Create(ctx, sess); err != nil {
		b.Fatalf("Create: %v", err)
	}

	messages := make([]Message, 120)
	base := time.Now().UTC().Truncate(time.Second)
	for i := range messages {
		role := core.RoleUser
		if i%2 == 1 {
			role = core.RoleAssistant
		}
		text := fmt.Sprintf("message %03d from benchmark", i)
		messages[i] = Message{
			SessionID:   sess.ID,
			Role:        role,
			Parts:       []core.Part{{Type: core.PartText, Text: text}},
			TextContent: text,
			DurationMs:  int64(i),
			CreatedAt:   base.Add(time.Duration(i) * time.Millisecond),
			Sequence:    i,
		}
	}

	if err := store.ReplaceMessages(ctx, sess.ID, messages); err != nil {
		b.Fatalf("seed ReplaceMessages: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := store.ReplaceMessages(ctx, sess.ID, messages); err != nil {
			b.Fatalf("ReplaceMessages: %v", err)
		}
	}
}
