package session

import (
	"context"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestCreateBranchContextEstimate(t *testing.T) {
	type checkpoint struct{ total, count, window int }
	baseline := checkpoint{total: 8400, count: 9, window: 32000}
	for _, tc := range []struct {
		name    string
		inherit bool
	}{
		{"tip", true},
		{"earlier_anchor", false},
		{"trailing_non_conversation_rows", true},
		{"trailing_compaction_tail", true},
		{"user_anchor_with_trailing_tools", true},
		{"compacted_after_anchor", false},
		{"no_active_assistant", false},
		{"zero_parent_total", false},
		{"empty_fork", false},
		{"path_note", true},
		{"no_context_window_column", true},
		{"idempotent_replay", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, source := newBranchTestStore(t)
			add := func(msg core.Message) Message {
				return addBranchTestMessage(t, store, source.ID, msg)
			}
			add(core.UserText("question"))
			anchor := add(core.AssistantText("answer"))
			opts := CreateBranchOptions{AnchorMessageID: anchor.ID}
			parent := baseline
			switch tc.name {
			case "earlier_anchor":
				add(core.UserText("next question"))
			case "trailing_non_conversation_rows":
				add(core.Message{Role: core.RoleEvent})
				add(core.Message{Role: core.RoleDeveloper})
			case "trailing_compaction_tail":
				tail := NewMessage(source.ID, core.AssistantText("retained duplicate"), -1)
				tail.CompactionTail = true
				must.NoErr(t, store.AddMessage(ctx, source.ID, tail))
			case "user_anchor_with_trailing_tools":
				opts.AnchorMessageID = add(core.UserText("follow-up")).ID
				add(core.ToolResultMessage("call-1", "shell", "ok", nil))
			case "compacted_after_anchor", "no_active_assistant":
				summary := *NewMessage(source.ID, core.UserText("[Context Compaction]\nsummary"), -1)
				must.NoErr(t, store.CompactMessages(ctx, source.ID, []Message{summary}))
				if tc.name == "no_active_assistant" {
					opts.AnchorMessageID = add(core.UserText("first prompt after compaction")).ID
				}
			case "zero_parent_total":
				parent.total = 0
			case "empty_fork":
				opts.AnchorMessageID = 0
			case "path_note":
				opts.PathNote = &BranchPathNote{Text: "check the previous approach"}
			case "idempotent_replay":
				opts.IdempotencyKey = "stable-checkpoint"
			}
			must.NoErr(t, store.UpdateContextEstimate(ctx, source.ID, parent.total, parent.count, parent.window))
			if tc.name == "no_context_window_column" {
				must.NoErr(t, must.ErrOf(store.db.Exec(`ALTER TABLE sessions DROP COLUMN last_context_window`)))
				store.hasLastContextWindow = false
			}
			result, err := store.CreateBranch(ctx, source.ID, opts)
			must.NoErr(t, err)
			var want checkpoint
			if tc.inherit {
				want = parent
			}
			if tc.name == "no_context_window_column" {
				want.window = 0
			}
			assertCheckpoint := func(id string) {
				t.Helper()
				child, err := store.Get(ctx, id)
				must.NoErr(t, err)
				if got := (checkpoint{child.LastTotalTokens, child.LastMessageCount, child.LastContextWindow}); got != want {
					t.Fatalf("committed checkpoint = %+v, want %+v", got, want)
				}
			}
			assertCheckpoint(result.Session.ID)
			if tc.name == "idempotent_replay" {
				must.NoErr(t, store.UpdateContextEstimate(ctx, source.ID, 19000, 11, 64000))
				replay, err := store.CreateBranch(ctx, source.ID, opts)
				must.NoErr(t, err)
				if !replay.Reused || replay.Session.ID != result.Session.ID {
					t.Fatalf("idempotent replay = %+v, want child %s", replay, result.Session.ID)
				}
				assertCheckpoint(replay.Session.ID)
			}
		})
	}
}
