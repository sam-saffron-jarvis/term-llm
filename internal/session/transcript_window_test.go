package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session/promptnav"
)

func TestTranscriptWindowAnchorAndFullBidirectionalWalk(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()

	const totalTurns = 182
	var allIDs []int64
	var promptIDs []int64
	for i := 1; i <= totalTurns; i++ {
		user := NewMessage(sess.ID, core.UserText(fmt.Sprintf("Prompt %03d", i)), -1)
		if err := store.AddMessage(ctx, sess.ID, user); err != nil {
			t.Fatalf("AddMessage user %d: %v", i, err)
		}
		promptIDs = append(promptIDs, user.ID)
		allIDs = append(allIDs, user.ID)

		asst := NewMessage(sess.ID, core.AssistantText(fmt.Sprintf("Answer %03d", i)), -1)
		if err := store.AddMessage(ctx, sess.ID, asst); err != nil {
			t.Fatalf("AddMessage assistant %d: %v", i, err)
		}
		allIDs = append(allIDs, asst.ID)
	}

	for name, reader := range map[string]TranscriptWindowReader{
		"sqlite":  store,
		"logging": NewLoggingStore(store, func(string, ...any) {}),
	} {
		t.Run(name, func(t *testing.T) {
			// Anchor at prompt #1 redistributes unused before_turns (4) to after_turns (6 -> 10),
			// returning turns 1..11 (22 rows) in one bounded read.
			firstMeta, firstMsgs, err := reader.GetTranscriptWindow(ctx, sess.ID, promptnav.WindowQuery{
				AnchorID:    promptIDs[0],
				BeforeTurns: 4,
				AfterTurns:  6,
			})
			if err != nil {
				t.Fatalf("anchor #1: %v", err)
			}
			if firstMeta.HasMoreBefore || !firstMeta.HasMoreAfter || firstMeta.NextAfter == 0 {
				t.Fatalf("anchor #1 meta=%+v, want HasMoreBefore=false HasMoreAfter=true", firstMeta)
			}
			if len(firstMsgs) != 22 || firstMsgs[0].ID != promptIDs[0] || firstMsgs[20].ID != promptIDs[10] {
				t.Fatalf("anchor #1 got %d rows first=%d last=%d, want 22 rows covering turns 1..11",
					len(firstMsgs), firstMsgs[0].ID, firstMsgs[len(firstMsgs)-1].ID)
			}

			// Walk forward from turn 1 all the way to turn 182 with zero skipped or duplicate rows.
			forwardIDs := make([]int64, 0, len(allIDs))
			for _, m := range firstMsgs {
				forwardIDs = append(forwardIDs, m.ID)
			}
			meta := firstMeta
			steps := 0
			for meta.HasMoreAfter {
				steps++
				if steps > 40 {
					t.Fatalf("too many forward steps: %d", steps)
				}
				nextMeta, batch, err := reader.GetTranscriptWindow(ctx, sess.ID, promptnav.WindowQuery{
					AfterID: meta.NextAfter,
					Turns:   6,
				})
				if err != nil {
					t.Fatalf("forward step %d: %v", steps, err)
				}
				for _, m := range batch {
					forwardIDs = append(forwardIDs, m.ID)
				}
				meta = nextMeta
			}
			if len(forwardIDs) != len(allIDs) {
				t.Fatalf("forward walk len=%d, want %d", len(forwardIDs), len(allIDs))
			}
			for i := range allIDs {
				if forwardIDs[i] != allIDs[i] {
					t.Fatalf("forward walk mismatch at %d: got %d want %d", i, forwardIDs[i], allIDs[i])
				}
			}

			// Anchor at the final prompt and walk backward all the way to turn 1.
			lastMeta, lastMsgs, err := reader.GetTranscriptWindow(ctx, sess.ID, promptnav.WindowQuery{
				AnchorID:    promptIDs[totalTurns-1],
				BeforeTurns: 4,
				AfterTurns:  6,
			})
			if err != nil {
				t.Fatalf("anchor last: %v", err)
			}
			if !lastMeta.HasMoreBefore || lastMeta.HasMoreAfter || len(lastMsgs) != 10 {
				t.Fatalf("anchor last meta=%+v len=%d, want HasMoreBefore=true HasMoreAfter=false len=10", lastMeta, len(lastMsgs))
			}

			chunks := [][]Message{lastMsgs}
			meta = lastMeta
			steps = 0
			for meta.HasMoreBefore {
				steps++
				if steps > 40 {
					t.Fatalf("too many backward steps: %d", steps)
				}
				prevMeta, batch, err := reader.GetTranscriptWindow(ctx, sess.ID, promptnav.WindowQuery{
					BeforeID: meta.NextBefore,
					Turns:    6,
				})
				if err != nil {
					t.Fatalf("backward step %d: %v", steps, err)
				}
				chunks = append(chunks, batch)
				meta = prevMeta
			}
			backwardIDs := make([]int64, 0, len(allIDs))
			for i := len(chunks) - 1; i >= 0; i-- {
				for _, m := range chunks[i] {
					backwardIDs = append(backwardIDs, m.ID)
				}
			}
			if len(backwardIDs) != len(allIDs) {
				t.Fatalf("backward walk len=%d, want %d", len(backwardIDs), len(allIDs))
			}
			for i := range allIDs {
				if backwardIDs[i] != allIDs[i] {
					t.Fatalf("backward walk mismatch at %d: got %d want %d", i, backwardIDs[i], allIDs[i])
				}
			}
		})
	}
}

func TestTranscriptWindowPreservesNonPromptTurnsAndSkipsHiddenRows(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()

	compactionTailUser := NewMessage(sess.ID, core.UserText("replayed prompt"), -1)
	compactionTailUser.CompactionTail = true
	compactionTailAsst := NewMessage(sess.ID, core.AssistantText("replayed reply"), -1)
	compactionTailAsst.CompactionTail = true

	prompt1 := NewMessage(sess.ID, core.UserText("Prompt 1"), -1)
	prompt2 := NewMessage(sess.ID, core.UserText("Prompt 2"), -1)
	pathNote := NewPathNoteMessage(sess.ID, "branch note", core.PathNoteProvenance{SourceSessionID: "parent"}, -1)
	jobNotice := NewMessage(sess.ID, core.JobNotificationText("job done", core.JobNotificationProvenance{JobID: "j1", RunID: "r1", Status: "succeeded"}), -1)
	compactionSummary := NewMessage(sess.ID, core.UserText(engine.SummaryPrefix+"summary"), -1)

	seed := []*Message{
		NewMessage(sess.ID, core.SystemText("sys"), -1),
		pathNote,
		prompt1,
		NewMessage(sess.ID, core.AssistantText("Reply 1"), -1),
		NewMessage(sess.ID, core.Message{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartGoalSteering}, {Type: core.PartText, Text: "hidden"}}}, -1),
		jobNotice,
		NewMessage(sess.ID, core.AssistantText("Job follow-up"), -1),
		compactionSummary,
		compactionTailUser,
		compactionTailAsst,
		NewMessage(sess.ID, core.StallGuardNudgeText("hidden nudge"), -1),
		prompt2,
		NewMessage(sess.ID, core.AssistantText("Reply 2"), -1),
	}
	for i, msg := range seed {
		if err := store.AddMessage(ctx, sess.ID, msg); err != nil {
			t.Fatalf("AddMessage %d: %v", i, err)
		}
	}

	// Anchor on prompt1 with before=1, after=1 -> includes leading pathNote before,
	// prompt1 turn, and jobNotice turn after; then stepping after gets compaction + tail paired, then prompt2.
	meta, msgs, err := store.GetTranscriptWindow(ctx, sess.ID, promptnav.WindowQuery{
		AnchorID:    prompt1.ID,
		BeforeTurns: 1,
		AfterTurns:  1,
	})
	if err != nil {
		t.Fatalf("anchor prompt1: %v", err)
	}
	if meta.HasMoreBefore || !meta.HasMoreAfter {
		t.Fatalf("meta=%+v, want HasMoreBefore=false HasMoreAfter=true", meta)
	}
	gotIDs := make([]int64, 0, 12)
	for _, m := range msgs {
		gotIDs = append(gotIDs, m.ID)
	}
	for meta.HasMoreAfter {
		nextMeta, batch, err := store.GetTranscriptWindow(ctx, sess.ID, promptnav.WindowQuery{
			AfterID: meta.NextAfter,
			Turns:   1,
		})
		if err != nil {
			t.Fatalf("step after: %v", err)
		}
		for _, m := range batch {
			gotIDs = append(gotIDs, m.ID)
		}
		meta = nextMeta
	}

	wantVisibleIDs := []int64{
		pathNote.ID,
		prompt1.ID,
		seed[3].ID,
		jobNotice.ID,
		seed[6].ID,
		compactionSummary.ID,
		compactionTailUser.ID,
		compactionTailAsst.ID,
		prompt2.ID,
		seed[12].ID,
	}
	if len(gotIDs) != len(wantVisibleIDs) {
		t.Fatalf("walked IDs=%v, want %v", gotIDs, wantVisibleIDs)
	}
	for i := range wantVisibleIDs {
		if gotIDs[i] != wantVisibleIDs[i] {
			t.Fatalf("walked ID[%d]=%d, want %d (all=%v)", i, gotIDs[i], wantVisibleIDs[i], gotIDs)
		}
	}
}

func TestTranscriptWindowBudgetsAndErrorSemantics(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()

	p1 := NewMessage(sess.ID, core.UserText("small 1"), -1)
	a1 := NewMessage(sess.ID, core.AssistantText("reply 1"), -1)
	p2 := NewMessage(sess.ID, core.UserText("small 2"), -1)
	a2 := NewMessage(sess.ID, core.AssistantText(strings.Repeat("x", 4096)), -1)
	for _, msg := range []*Message{p1, a1, p2, a2} {
		if err := store.AddMessage(ctx, sess.ID, msg); err != nil {
			t.Fatalf("AddMessage: %v", err)
		}
	}

	// Missing cursor returns ErrCursorNotFound.
	if _, _, err := store.GetTranscriptWindow(ctx, sess.ID, promptnav.WindowQuery{BeforeID: 999_999, Turns: 4}); !errors.Is(err, promptnav.ErrCursorNotFound) {
		t.Fatalf("missing before cursor err=%v, want ErrCursorNotFound", err)
	}
	if _, _, err := store.GetTranscriptWindow(ctx, sess.ID, promptnav.WindowQuery{AfterID: 999_999, Turns: 4}); !errors.Is(err, promptnav.ErrCursorNotFound) {
		t.Fatalf("missing after cursor err=%v, want ErrCursorNotFound", err)
	}

	// Non-user anchor returns empty messages without error.
	meta, msgs, err := store.GetTranscriptWindow(ctx, sess.ID, promptnav.WindowQuery{AnchorID: a1.ID, BeforeTurns: 2, AfterTurns: 2})
	if err != nil || len(msgs) != 0 || meta.HasMoreBefore || meta.HasMoreAfter {
		t.Fatalf("non-user anchor meta=%+v len=%d err=%v, want empty", meta, len(msgs), err)
	}

	// Tight byte cap: anchor on p1 still succeeds (dropping oversized neighbor p2+a2),
	// while stepping directly into oversized p2+a2 returns ErrTurnTooLarge.
	origBytes := promptnav.JumpMaxDecodedBytes
	promptnav.JumpMaxDecodedBytes = 1024
	defer func() { promptnav.JumpMaxDecodedBytes = origBytes }()

	anchorMeta, anchorMsgs, err := store.GetTranscriptWindow(ctx, sess.ID, promptnav.WindowQuery{
		AnchorID:    p1.ID,
		BeforeTurns: 2,
		AfterTurns:  2,
	})
	if err != nil {
		t.Fatalf("anchor p1 with tight cap: %v", err)
	}
	if len(anchorMsgs) != 2 || !anchorMeta.HasMoreAfter || anchorMeta.NextAfter != a1.ID {
		t.Fatalf("anchor p1 meta=%+v len=%d, want 2 rows + HasMoreAfter=true NextAfter=%d", anchorMeta, len(anchorMsgs), a1.ID)
	}

	if _, _, err := store.GetTranscriptWindow(ctx, sess.ID, promptnav.WindowQuery{AfterID: a1.ID, Turns: 2}); !errors.Is(err, promptnav.ErrTurnTooLarge) {
		t.Fatalf("oversized after step err=%v, want ErrTurnTooLarge", err)
	}
	if _, _, err := store.GetTranscriptWindow(ctx, sess.ID, promptnav.WindowQuery{AnchorID: p2.ID, BeforeTurns: 1, AfterTurns: 1}); !errors.Is(err, promptnav.ErrTurnTooLarge) {
		t.Fatalf("oversized anchor err=%v, want ErrTurnTooLarge", err)
	}
}

func TestTranscriptWindowStreamingCumulativeByteCapAndProbes(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()

	// Seed 10 turns where each turn is ~700 bytes (~100B user + ~600B assistant).
	var prompts []*Message
	for i := 1; i <= 10; i++ {
		u := NewMessage(sess.ID, core.UserText(fmt.Sprintf("Prompt %02d %s", i, strings.Repeat("u", 80))), -1)
		a := NewMessage(sess.ID, core.AssistantText(fmt.Sprintf("Reply %02d %s", i, strings.Repeat("a", 550))), -1)
		if err := store.AddMessage(ctx, sess.ID, u); err != nil {
			t.Fatalf("AddMessage user %d: %v", i, err)
		}
		if err := store.AddMessage(ctx, sess.ID, a); err != nil {
			t.Fatalf("AddMessage asst %d: %v", i, err)
		}
		prompts = append(prompts, u)
	}

	// Cumulative byte cap (~5500 bytes) fits ~2 turns per directional read even though
	// 6 turns were requested, and must stop cleanly on turn boundaries without skipping rows.
	origBytes := promptnav.JumpMaxDecodedBytes
	promptnav.JumpMaxDecodedBytes = 5500
	defer func() { promptnav.JumpMaxDecodedBytes = origBytes }()

	meta, msgs, err := store.GetTranscriptWindow(ctx, sess.ID, promptnav.WindowQuery{
		AfterID: prompts[0].ID + 1, // after turn 1's assistant
		Turns:   6,
	})
	if err != nil {
		t.Fatalf("capped after scan: %v", err)
	}
	if !meta.HasMoreAfter || len(msgs) == 0 || len(msgs) >= 12 || len(msgs)%2 != 0 {
		t.Fatalf("capped after scan got len=%d meta=%+v, want non-empty partial complete turns < 6 turns", len(msgs), meta)
	}

	// Walk remaining turns forward and verify every turn 2..10 is visited in exact order.
	seen := make([]int64, 0, 18)
	for _, m := range msgs {
		seen = append(seen, m.ID)
	}
	for meta.HasMoreAfter {
		nextMeta, batch, err := store.GetTranscriptWindow(ctx, sess.ID, promptnav.WindowQuery{
			AfterID: meta.NextAfter,
			Turns:   6,
		})
		if err != nil {
			t.Fatalf("follow-up after scan: %v", err)
		}
		for _, m := range batch {
			seen = append(seen, m.ID)
		}
		meta = nextMeta
	}
	if len(seen) != 18 || seen[0] != prompts[1].ID || seen[len(seen)-1] != prompts[9].ID+1 {
		t.Fatalf("walked %d rows (%v), want 18 rows covering turns 2..10", len(seen), seen)
	}

	// Backward directional read under the same cumulative byte cap stops on complete turns too.
	backMeta, backMsgs, err := store.GetTranscriptWindow(ctx, sess.ID, promptnav.WindowQuery{
		BeforeID: prompts[9].ID,
		Turns:    6,
	})
	if err != nil {
		t.Fatalf("capped before scan: %v", err)
	}
	if !backMeta.HasMoreBefore || len(backMsgs) == 0 || len(backMsgs) >= 12 || len(backMsgs)%2 != 0 {
		t.Fatalf("capped before scan got len=%d meta=%+v, want non-empty partial complete turns < 6 turns", len(backMsgs), backMeta)
	}

	// Visibility probe with before_turns=0 / after_turns=0 stops immediately at cumulative byte cap.
	zeroMeta, zeroMsgs, err := store.GetTranscriptWindow(ctx, sess.ID, promptnav.WindowQuery{
		AnchorID:    prompts[5].ID,
		BeforeTurns: 0,
		AfterTurns:  0,
	})
	if err != nil {
		t.Fatalf("zero-neighbor anchor: %v", err)
	}
	if len(zeroMsgs) != 2 || !zeroMeta.HasMoreBefore || !zeroMeta.HasMoreAfter {
		t.Fatalf("zero-neighbor anchor len=%d meta=%+v, want 2 rows with both HasMore flags true", len(zeroMsgs), zeroMeta)
	}
}
