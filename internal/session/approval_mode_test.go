package session

import (
	"context"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestSQLiteStorePersistsApprovalMode(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	sess := &Session{ID: NewID(), Provider: "mock", Model: "mock", Mode: ModeChat, ApprovalMode: ApprovalModeAuto}
	must.NoErr(t, store.Create(ctx, sess), "Create")
	got, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get")
	if got.ApprovalMode != ApprovalModeAuto {
		t.Fatalf("ApprovalMode after create = %q, want %q", got.ApprovalMode, ApprovalModeAuto)
	}

	got.ApprovalMode = ApprovalModePrompt
	must.NoErr(t, store.Update(ctx, got), "Update")
	got, err = store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get after update")
	if got.ApprovalMode != ApprovalModePrompt {
		t.Fatalf("ApprovalMode after update = %q, want %q", got.ApprovalMode, ApprovalModePrompt)
	}
}
