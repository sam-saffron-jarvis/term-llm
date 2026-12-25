package session

import (
	"context"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestTranscriptRowHasDisplayBodyForGuardianOnlyToolResult(t *testing.T) {
	result := &core.ToolResult{ID: "call-shell", GuardianReviews: []core.GuardianReview{{Outcome: "approved", Message: "guardian: approved"}}}
	if !transcriptRowHasDisplayBody(core.RoleTool, []core.Part{{Type: core.PartToolResult, ToolResult: result}}, nil) {
		t.Fatal("guardian-only tool result should be visible in transcript index")
	}
}

func TestSQLitePersistsToolActivityPart(t *testing.T) {
	store := newTestStore(t)

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "chatgpt", Model: "gpt-test", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")
	activity := &core.ToolActivity{
		ID:        "ws_1",
		Name:      core.WebSearchToolName,
		Info:      "(discourse news)",
		Arguments: []byte(`{"query":"discourse news"}`),
		Status:    core.ToolActivityCompleted,
	}
	if !transcriptRowHasDisplayBody(core.RoleAssistant, []core.Part{{Type: core.PartToolActivity, ToolActivity: activity}}, nil) {
		t.Fatal("activity-only assistant row should be visible in transcript index")
	}
	msg := NewMessage(sess.ID, core.Message{Role: core.RoleAssistant, Parts: []core.Part{
		{Type: core.PartText, Text: "answer"},
		{Type: core.PartToolActivity, ToolActivity: activity},
	}}, -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, msg), "AddMessage")

	messages, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages")
	if len(messages) != 1 || len(messages[0].Parts) != 2 {
		t.Fatalf("messages = %#v", messages)
	}
	reloadedActivity := messages[0].Parts[1].ToolActivity
	if messages[0].Parts[1].Type != core.PartToolActivity || reloadedActivity == nil || reloadedActivity.ID != "ws_1" || reloadedActivity.Info != "(discourse news)" || string(reloadedActivity.Arguments) != `{"query":"discourse news"}` || reloadedActivity.Status != core.ToolActivityCompleted {
		t.Fatalf("reloaded activity = %#v", messages[0].Parts[1])
	}
}
