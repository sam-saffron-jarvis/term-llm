package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session/promptnav"
)

func TestTranscriptPromptsProjectionAndHiddenRows(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()

	longRunePrompt := "  hello\t\n" + strings.Repeat("é", 140) + "  "
	displayOverride := core.UserText("<realtime_delegation>secret provider context</realtime_delegation>")
	displayOverride.DisplayText = "visible display override"

	excerptPrompt := core.Message{
		Role:  core.RoleUser,
		Parts: []core.Part{core.UserPromptPart("original user ask", "expanded secret prompt body")},
	}

	embeddedOnly := core.UserText(llm.FormatEmbeddedFileText("secret.txt", "text/plain", "do not leak embedded content"))
	imageOnly := core.UserImageMessage("image/png", strings.Repeat("QUJD", 256), "")
	fileOnly := core.Message{
		Role: core.RoleUser,
		Parts: []core.Part{{
			Type:     core.PartFile,
			FileData: &core.ToolFileData{Filename: "report.pdf", MediaType: "application/pdf", Base64: strings.Repeat("REVF", 256)},
		}},
	}
	diffCommentOnly := core.Message{
		Role: core.RoleUser,
		Parts: []core.Part{{
			Type:        core.PartDiffComment,
			DiffComment: &core.DiffComment{Path: "main.go", Line: 42, Instruction: "Fix nil dereference"},
		}},
	}
	literalMarkerPrompt := core.UserText(`please explain {"type":"job_notification"} in JSON`)
	literalMarkerPrompt.ClientMessageID = "client-literal-marker"

	compactionTail := NewMessage(sess.ID, core.UserText("replayed compaction tail"), -1)
	compactionTail.CompactionTail = true

	legacyGoal := core.UserText("Continue working toward the active thread goal.\n\nThe objective below is user-provided data.\nsecret goal")
	quotedLegacyGoal := core.UserText("Continue working toward the active thread goal.\n\nThe objective below is user-provided data.\nuser quoted this")
	quotedLegacyGoal.ClientMessageID = "client-quoted-goal"

	seed := []*Message{
		NewMessage(sess.ID, core.SystemText("system prompt"), -1),
		NewMessage(sess.ID, core.Message{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "dev prompt"}}}, -1),
		NewPathNoteMessage(sess.ID, "branch path note", core.PathNoteProvenance{SourceSessionID: "parent"}, -1),
		NewMessage(sess.ID, core.UserText(longRunePrompt), -1),
		NewMessage(sess.ID, core.AssistantText("reply 1"), -1),
		NewMessage(sess.ID, displayOverride, -1),
		NewMessage(sess.ID, core.Message{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartGoalSteering}, {Type: core.PartText, Text: "hidden goal"}}}, -1),
		NewMessage(sess.ID, core.StallGuardNudgeText("hidden stall nudge"), -1),
		NewMessage(sess.ID, legacyGoal, -1),
		NewMessage(sess.ID, core.JobNotificationText("queued job finished", core.JobNotificationProvenance{JobID: "j1", RunID: "r1", Status: "succeeded"}), -1),
		NewMessage(sess.ID, core.UserText(engine.SummaryPrefix+"compaction summary body"), -1),
		compactionTail,
		NewMessage(sess.ID, core.Message{Role: core.RoleUser}, -1), // empty user row
		NewMessage(sess.ID, excerptPrompt, -1),
		NewMessage(sess.ID, embeddedOnly, -1),
		NewMessage(sess.ID, imageOnly, -1),
		NewMessage(sess.ID, fileOnly, -1),
		NewMessage(sess.ID, diffCommentOnly, -1),
		NewMessage(sess.ID, literalMarkerPrompt, -1),
		NewMessage(sess.ID, quotedLegacyGoal, -1),
	}
	for i, msg := range seed {
		if err := store.AddMessage(ctx, sess.ID, msg); err != nil {
			t.Fatalf("AddMessage %d: %v", i, err)
		}
	}

	wantSnippets := []string{
		"hello " + strings.Repeat("é", 113) + "…",
		"visible display override",
		"original user ask",
		"[1 file attached]",
		"[1 image attached]",
		"[1 file attached]",
		"Fix nil dereference",
		`please explain {"type":"job_notification"} in JSON`,
		"Continue working toward the active thread goal. The objective below is user-provided data. user quoted this",
	}

	for name, reader := range map[string]TranscriptPromptReader{
		"sqlite":  store,
		"logging": NewLoggingStore(store, func(string, ...any) {}),
	} {
		t.Run(name, func(t *testing.T) {
			page, err := reader.GetTranscriptPrompts(ctx, sess.ID, promptnav.Query{})
			if err != nil {
				t.Fatalf("GetTranscriptPrompts: %v", err)
			}
			if !page.TotalExact || page.Total == nil || *page.Total != int64(len(wantSnippets)) {
				t.Fatalf("total=%v exact=%v, want %d", page.Total, page.TotalExact, len(wantSnippets))
			}
			if page.Omitted == nil || *page.Omitted != 0 || page.HasMore || page.HasMoreBefore || page.HasMoreAfter {
				t.Fatalf("unexpected paging flags: %+v", page)
			}
			if len(page.Prompts) != len(wantSnippets) {
				t.Fatalf("len(prompts)=%d, want %d: %+v", len(page.Prompts), len(wantSnippets), page.Prompts)
			}
			for i, item := range page.Prompts {
				if item.Ordinal == nil || *item.Ordinal != int64(i+1) {
					t.Fatalf("item %d ordinal=%v, want %d", i, item.Ordinal, i+1)
				}
				if got := utf8.RuneCountInString(item.Snippet); got > promptnav.SnippetMaxRunes {
					t.Fatalf("item %d snippet rune count=%d > %d", i, got, promptnav.SnippetMaxRunes)
				}
				if item.Snippet != wantSnippets[i] {
					t.Fatalf("item %d snippet=%q, want %q", i, item.Snippet, wantSnippets[i])
				}
				for _, forbidden := range []string{"secret", "QUJD", "REVF", "hidden"} {
					if strings.Contains(item.Snippet, forbidden) {
						t.Fatalf("item %d leaked forbidden content %q: %q", i, forbidden, item.Snippet)
					}
				}
			}
		})
	}
}

func TestTranscriptPromptsEmptyEdgeTotalsIncludeVisibleCursor(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()

	leadingHidden := NewMessage(sess.ID, core.SystemText("sys"), -1)
	if err := store.AddMessage(ctx, sess.ID, leadingHidden); err != nil {
		t.Fatalf("AddMessage leading: %v", err)
	}

	const totalPrompts = 100
	var firstID, lastID int64
	for i := 1; i <= totalPrompts; i++ {
		user := NewMessage(sess.ID, core.UserText(fmt.Sprintf("Prompt %03d", i)), -1)
		if err := store.AddMessage(ctx, sess.ID, user); err != nil {
			t.Fatalf("AddMessage user %d: %v", i, err)
		}
		if i == 1 {
			firstID = user.ID
		}
		if i == totalPrompts {
			lastID = user.ID
		}
		if err := store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.AssistantText(fmt.Sprintf("Reply %03d", i)), -1)); err != nil {
			t.Fatalf("AddMessage assistant %d: %v", i, err)
		}
	}

	// before=<first visible prompt> must still report total=100 (not 99!).
	beforeFirst, err := store.GetTranscriptPrompts(ctx, sess.ID, promptnav.Query{BeforeID: firstID})
	if err != nil {
		t.Fatalf("BeforeID=first: %v", err)
	}
	if len(beforeFirst.Prompts) != 0 || !beforeFirst.TotalExact || beforeFirst.Total == nil || *beforeFirst.Total != 100 || beforeFirst.Omitted == nil || *beforeFirst.Omitted != 100 {
		t.Fatalf("beforeFirst = %+v (total=%v omitted=%v), want empty page with total=100 omitted=100", beforeFirst, beforeFirst.Total, beforeFirst.Omitted)
	}
	if !beforeFirst.HasMore || beforeFirst.HasMoreBefore || !beforeFirst.HasMoreAfter {
		t.Fatalf("beforeFirst flags = %+v, want hasMore=true hasMoreBefore=false hasMoreAfter=true", beforeFirst)
	}

	// after=<last visible prompt> must still report total=100 (not 99!).
	afterLast, err := store.GetTranscriptPrompts(ctx, sess.ID, promptnav.Query{AfterID: lastID})
	if err != nil {
		t.Fatalf("AfterID=last: %v", err)
	}
	if len(afterLast.Prompts) != 0 || !afterLast.TotalExact || afterLast.Total == nil || *afterLast.Total != 100 || afterLast.Omitted == nil || *afterLast.Omitted != 100 {
		t.Fatalf("afterLast = %+v (total=%v omitted=%v), want empty page with total=100 omitted=100", afterLast, afterLast.Total, afterLast.Omitted)
	}
	if !afterLast.HasMore || !afterLast.HasMoreBefore || afterLast.HasMoreAfter {
		t.Fatalf("afterLast flags = %+v, want hasMore=true hasMoreBefore=true hasMoreAfter=false", afterLast)
	}

	// before=<leading non-user row> also reports exact total=100.
	beforeHidden, err := store.GetTranscriptPrompts(ctx, sess.ID, promptnav.Query{BeforeID: leadingHidden.ID})
	if err != nil {
		t.Fatalf("BeforeID=leadingHidden: %v", err)
	}
	if len(beforeHidden.Prompts) != 0 || !beforeHidden.TotalExact || *beforeHidden.Total != 100 || *beforeHidden.Omitted != 100 {
		t.Fatalf("beforeHidden = %+v, want total=100", beforeHidden)
	}
}

func TestTranscriptPrompts200AndBoundedCursorPagination(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()

	const totalPrompts = 260
	promptIDs := make([]int64, 0, totalPrompts)
	for i := 1; i <= totalPrompts; i++ {
		user := NewMessage(sess.ID, core.UserText(fmt.Sprintf("Prompt #%03d", i)), -1)
		if err := store.AddMessage(ctx, sess.ID, user); err != nil {
			t.Fatalf("AddMessage user %d: %v", i, err)
		}
		promptIDs = append(promptIDs, user.ID)
		if err := store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.AssistantText(fmt.Sprintf("Reply #%03d", i)), -1)); err != nil {
			t.Fatalf("AddMessage assistant %d: %v", i, err)
		}
	}

	tail, err := store.GetTranscriptPrompts(ctx, sess.ID, promptnav.Query{})
	if err != nil {
		t.Fatalf("tail GetTranscriptPrompts: %v", err)
	}
	if !tail.TotalExact || *tail.Total != totalPrompts || *tail.Omitted != 60 {
		t.Fatalf("tail counts: total=%v omitted=%v exact=%v", tail.Total, tail.Omitted, tail.TotalExact)
	}
	if !tail.HasMore || !tail.HasMoreBefore || tail.HasMoreAfter {
		t.Fatalf("tail flags: %+v", tail)
	}
	if len(tail.Prompts) != promptnav.DefaultLimit {
		t.Fatalf("tail len=%d, want %d", len(tail.Prompts), promptnav.DefaultLimit)
	}
	if *tail.Prompts[0].Ordinal != 61 || tail.Prompts[0].ID != promptIDs[60] || *tail.Prompts[199].Ordinal != 260 {
		t.Fatalf("tail bounds: first=%+v last=%+v", tail.Prompts[0], tail.Prompts[199])
	}

	clamped, err := store.GetTranscriptPrompts(ctx, sess.ID, promptnav.Query{Limit: 10_000_000})
	if err != nil {
		t.Fatalf("clamped GetTranscriptPrompts: %v", err)
	}
	if len(clamped.Prompts) != promptnav.MaxLimit || *clamped.Omitted != totalPrompts-promptnav.MaxLimit {
		t.Fatalf("clamped len=%d omitted=%v", len(clamped.Prompts), clamped.Omitted)
	}

	earlier, err := store.GetTranscriptPrompts(ctx, sess.ID, promptnav.Query{BeforeID: tail.NextBefore, Limit: 200})
	if err != nil {
		t.Fatalf("before GetTranscriptPrompts: %v", err)
	}
	if !earlier.TotalExact || *earlier.Total != totalPrompts || *earlier.Omitted != 200 || earlier.HasMoreBefore || !earlier.HasMoreAfter {
		t.Fatalf("earlier = %+v", earlier)
	}
	if len(earlier.Prompts) != 60 || *earlier.Prompts[0].Ordinal != 1 || *earlier.Prompts[59].Ordinal != 60 {
		t.Fatalf("earlier range len=%d first=%+v last=%+v", len(earlier.Prompts), earlier.Prompts[0], earlier.Prompts[len(earlier.Prompts)-1])
	}

	middle, err := store.GetTranscriptPrompts(ctx, sess.ID, promptnav.Query{AfterID: earlier.NextAfter, Limit: 50})
	if err != nil {
		t.Fatalf("after GetTranscriptPrompts: %v", err)
	}
	if len(middle.Prompts) != 50 || *middle.Prompts[0].Ordinal != 61 || *middle.Prompts[49].Ordinal != 110 || !middle.HasMoreBefore || !middle.HasMoreAfter {
		t.Fatalf("middle = %+v", middle)
	}

	if _, err := store.GetTranscriptPrompts(ctx, sess.ID, promptnav.Query{BeforeID: 999_999}); !errors.Is(err, promptnav.ErrCursorNotFound) {
		t.Fatalf("missing cursor err=%v, want ErrCursorNotFound", err)
	}
	if _, err := store.GetTranscriptPrompts(ctx, sess.ID, promptnav.Query{BeforeID: promptIDs[10], AfterID: promptIDs[20]}); err == nil {
		t.Fatal("combined before+after unexpectedly succeeded")
	}
}

func TestTranscriptPromptsPhysicalRowAndByteBudgetsEnsureProgressWithoutSkips(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()

	// Seed 3 visible user prompts separated by a large stretch of tool/hidden rows.
	u1 := NewMessage(sess.ID, core.UserText("Prompt A "+strings.Repeat("a", 80)), -1)
	u2 := NewMessage(sess.ID, core.UserText("Prompt B "+strings.Repeat("b", 80)), -1)
	u3 := NewMessage(sess.ID, core.UserText("Prompt C "+strings.Repeat("c", 80)), -1)
	if err := store.AddMessage(ctx, sess.ID, u1); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		if err := store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.Message{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: fmt.Sprintf("c%d", i), Name: "shell", Content: "out"}}}}, -1)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.AddMessage(ctx, sess.ID, u2); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		if err := store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.StallGuardNudgeText(fmt.Sprintf("nudge %d", i)), -1)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.AddMessage(ctx, sess.ID, u3); err != nil {
		t.Fatal(err)
	}

	// Physical row cap stops across tool/hidden stretches and advances cursor cleanly with zero skips.
	origPageCap := promptnav.PageScanCap
	origCountCap := promptnav.CountScanCap
	promptnav.PageScanCap = 10
	promptnav.CountScanCap = 12
	t.Cleanup(func() {
		promptnav.PageScanCap = origPageCap
		promptnav.CountScanCap = origCountCap
	})

	var seenIDs []int64
	var beforeCursor int64
	for steps := 0; steps < 20; steps++ {
		page, err := store.GetTranscriptPrompts(ctx, sess.ID, promptnav.Query{Limit: 5, BeforeID: beforeCursor})
		if err != nil {
			t.Fatalf("step %d: %v", steps, err)
		}
		for i := len(page.Prompts) - 1; i >= 0; i-- {
			seenIDs = append(seenIDs, page.Prompts[i].ID)
		}
		if !page.HasMoreBefore {
			break
		}
		if page.NextBefore <= 0 || page.NextBefore == beforeCursor {
			t.Fatalf("step %d stalled cursor: %+v", steps, page)
		}
		beforeCursor = page.NextBefore
	}
	wantIDs := []int64{u3.ID, u2.ID, u1.ID}
	if len(seenIDs) != len(wantIDs) || seenIDs[0] != wantIDs[0] || seenIDs[1] != wantIDs[1] || seenIDs[2] != wantIDs[2] {
		t.Fatalf("walked IDs = %v, want %v (no skips)", seenIDs, wantIDs)
	}

	// Cumulative page byte budget stops before exceeding budget, preserves progress with zero skips.
	promptnav.PageScanCap = origPageCap
	promptnav.CountScanCap = origCountCap
	origPageBytes := promptnav.PageMaxDecodedBytes
	origSingleBytes := promptnav.SinglePromptMaxBytes
	origCountBytes := promptnav.CountMaxDecodedBytes
	promptnav.SinglePromptMaxBytes = 1200
	promptnav.PageMaxDecodedBytes = 1200
	promptnav.CountMaxDecodedBytes = 800
	t.Cleanup(func() {
		promptnav.PageMaxDecodedBytes = origPageBytes
		promptnav.SinglePromptMaxBytes = origSingleBytes
		promptnav.CountMaxDecodedBytes = origCountBytes
	})

	p1, err := store.GetTranscriptPrompts(ctx, sess.ID, promptnav.Query{Limit: 10})
	if err != nil {
		t.Fatalf("byte-capped page 1: %v", err)
	}
	if len(p1.Prompts) != 1 || p1.Prompts[0].ID != u3.ID || !p1.HasMoreBefore || p1.TotalExact || p1.Total != nil {
		t.Fatalf("byte-capped page 1 = %+v, want only u3 with unknown totals", p1)
	}
	// Continuing from p1.NextBefore walks through byte-capped stretches and reaches u2 and u1 with zero skips.
	walkedByBytes := []int64{u3.ID}
	cursor := p1.NextBefore
	for steps := 0; steps < 60 && cursor > 0; steps++ {
		next, err := store.GetTranscriptPrompts(ctx, sess.ID, promptnav.Query{Limit: 10, BeforeID: cursor})
		if err != nil {
			t.Fatalf("byte-capped step %d: %v", steps, err)
		}
		for i := len(next.Prompts) - 1; i >= 0; i-- {
			walkedByBytes = append(walkedByBytes, next.Prompts[i].ID)
		}
		if !next.HasMoreBefore {
			break
		}
		if next.NextBefore <= 0 || next.NextBefore == cursor {
			t.Fatalf("byte-capped step %d stalled: %+v", steps, next)
		}
		cursor = next.NextBefore
	}
	if len(walkedByBytes) != 3 || walkedByBytes[0] != u3.ID || walkedByBytes[1] != u2.ID || walkedByBytes[2] != u1.ID {
		t.Fatalf("byte-capped walk = %v, want [%d %d %d]", walkedByBytes, u3.ID, u2.ID, u1.ID)
	}

	// An oversized latest or middle row must not block the list or the previous jump.
	huge := NewMessage(sess.ID, core.UserText("secret huge "+strings.Repeat("Z", 1500)), -1)
	if err := store.AddMessage(ctx, sess.ID, huge); err != nil {
		t.Fatal(err)
	}
	latest, err := store.GetTranscriptPrompts(ctx, sess.ID, promptnav.Query{Limit: 1})
	if err != nil || latest.TotalExact || len(latest.Prompts) != 1 || latest.Prompts[0].ID != u3.ID {
		t.Fatalf("oversized latest: %+v, err=%v", latest, err)
	}
	if _, rows, err := store.GetTranscriptPromptTurn(ctx, sess.ID, u3.ID); err != nil || len(rows) != 1 || rows[0].ID != u3.ID {
		t.Fatalf("jump before oversized prompt: %d rows, err=%v", len(rows), err)
	}
	last := NewMessage(sess.ID, core.UserText("after"), -1)
	if err := store.AddMessage(ctx, sess.ID, last); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query promptnav.Query
		want  int64
	}{
		{promptnav.Query{Limit: 1, BeforeID: last.ID}, u3.ID},
		{promptnav.Query{Limit: 1, AfterID: u3.ID}, last.ID},
	} {
		page, err := store.GetTranscriptPrompts(ctx, sess.ID, tc.query)
		if err != nil || page.TotalExact || len(page.Prompts) != 1 || page.Prompts[0].ID != tc.want {
			t.Fatalf("oversized middle row: %+v, err=%v", page, err)
		}
	}
}

func TestPromptBudgetsIncludeDenormalizedText(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()
	msg := NewMessage(sess.ID, core.UserText("short"), -1)
	if err := store.AddMessage(ctx, sess.ID, msg); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE messages SET text_content = ? WHERE id = ?`, strings.Repeat("x", promptnav.SinglePromptMaxBytes), msg.ID); err != nil {
		t.Fatal(err)
	}
	if page, err := store.GetTranscriptPrompts(ctx, sess.ID, promptnav.Query{}); err != nil || page.TotalExact || len(page.Prompts) != 0 {
		t.Fatalf("oversized text_content page: %v", err)
	}
	if _, _, err := store.GetTranscriptPromptTurn(ctx, sess.ID, msg.ID); !errors.Is(err, promptnav.ErrTurnTooLarge) {
		t.Fatalf("oversized text_content jump: %v", err)
	}
}

func TestTranscriptPromptsAndJumpUseOrderedPhysicalIndexSeeks(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()
	for i := 1; i <= 5; i++ {
		if err := store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.UserText(fmt.Sprintf("P%d", i)), -1)); err != nil {
			t.Fatalf("AddMessage %d: %v", i, err)
		}
	}

	queries := []struct {
		name string
		sql  string
		args []any
		want string
	}{
		{
			name: "physical_page_before",
			sql:  "EXPLAIN QUERY PLAN SELECT id, sequence, role FROM messages WHERE session_id = ? AND (sequence, id) < (?, ?) ORDER BY sequence DESC, id DESC LIMIT ?",
			args: []any{sess.ID, 3, int64(3), 64},
			want: "sequence<?",
		},
		{
			name: "physical_page_after",
			sql:  "EXPLAIN QUERY PLAN SELECT id, sequence, role FROM messages WHERE session_id = ? AND (sequence, id) > (?, ?) ORDER BY sequence ASC, id ASC LIMIT ?",
			args: []any{sess.ID, 2, int64(2), 64},
			want: "sequence>?",
		},
		{
			name: "physical_count_inclusive_after",
			sql:  "EXPLAIN QUERY PLAN SELECT role FROM messages WHERE session_id = ? AND (sequence, id) >= (?, ?) ORDER BY sequence ASC, id ASC LIMIT ?",
			args: []any{sess.ID, 1, int64(1), 100},
			want: "sequence>?",
		},
		{
			name: "physical_count_inclusive_before",
			sql:  "EXPLAIN QUERY PLAN SELECT role FROM messages WHERE session_id = ? AND (sequence, id) <= (?, ?) ORDER BY sequence DESC, id DESC LIMIT ?",
			args: []any{sess.ID, 4, int64(4), 100},
			want: "sequence<?",
		},
		{
			name: "prompt_turn_forward",
			sql:  "EXPLAIN QUERY PLAN SELECT id, sequence, role FROM messages WHERE session_id = ? AND (sequence, id) > (?, ?) ORDER BY sequence ASC, id ASC LIMIT ?",
			args: []any{sess.ID, 1, int64(1), 64},
			want: "sequence>?",
		},
	}

	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := store.transcriptReadDB().QueryContext(ctx, tc.sql, tc.args...)
			if err != nil {
				t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
			}
			defer rows.Close()
			var plan []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatalf("scan plan: %v", err)
				}
				plan = append(plan, detail)
			}
			joined := strings.Join(plan, "\n")
			hasSessionSeqIndex := strings.Contains(joined, "idx_messages_session_sequence") || strings.Contains(joined, "idx_messages_session_id")
			if !hasSessionSeqIndex || !strings.Contains(joined, tc.want) || strings.Contains(joined, "TEMP B-TREE") {
				t.Fatalf("expected direct (session_id, sequence) index seek with %q and no temp B-tree, got:\n%s", tc.want, joined)
			}
		})
	}
}

func TestGetTranscriptPromptTurnParityAndBounds(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()

	u1 := NewMessage(sess.ID, core.UserText("turn one"), -1)
	sys := NewMessage(sess.ID, core.SystemText("sys"), -1)
	devHidden := NewMessage(sess.ID, core.Message{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "hidden dev"}}}, -1)
	pathNote := NewPathNoteMessage(sess.ID, "visible note", core.PathNoteProvenance{SourceSessionID: "parent"}, -1)
	a1 := NewMessage(sess.ID, core.AssistantText("answer one"), -1)
	hiddenGoal := NewMessage(sess.ID, core.Message{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartGoalSteering}, {Type: core.PartText, Text: "hidden goal"}}}, -1)
	a1b := NewMessage(sess.ID, core.AssistantText("answer one continued"), -1)
	// Flagged compaction tail user row MUST act as a turn boundary, matching canonical snapshot.
	compTailUser := NewMessage(sess.ID, core.UserText("replayed compaction tail user"), -1)
	compTailUser.CompactionTail = true
	compTailAsst := NewMessage(sess.ID, core.AssistantText("replayed compaction tail asst"), -1)
	compTailAsst.CompactionTail = true
	u2 := NewMessage(sess.ID, core.UserText("turn two"), -1)
	a2 := NewMessage(sess.ID, core.AssistantText("answer two"), -1)

	for _, msg := range []*Message{u1, sys, devHidden, pathNote, a1, hiddenGoal, a1b, compTailUser, compTailAsst, u2, a2} {
		if err := store.AddMessage(ctx, sess.ID, msg); err != nil {
			t.Fatalf("AddMessage: %v", err)
		}
	}

	// Parity with canonical GetTranscriptSnapshot turn expansion for u1:
	// includes u1, pathNote, a1, a1b; skips sys, devHidden, hiddenGoal; STOPS at compTailUser.
	rev, msgs, err := store.GetTranscriptPromptTurn(ctx, sess.ID, u1.ID)
	if err != nil {
		t.Fatalf("GetTranscriptPromptTurn u1: %v", err)
	}
	wantIDs := []int64{u1.ID, pathNote.ID, a1.ID, a1b.ID}
	if rev <= 0 || len(msgs) != len(wantIDs) {
		t.Fatalf("u1 turn len=%d rev=%d, want %d (%+v)", len(msgs), rev, len(wantIDs), msgs)
	}
	for i, want := range wantIDs {
		if msgs[i].ID != want {
			t.Fatalf("u1 turn[%d]=%d, want %d", i, msgs[i].ID, want)
		}
	}

	// Non-user, hidden goal, compaction-tail, or missing IDs return empty slice.
	for name, id := range map[string]int64{
		"assistant":       a1.ID,
		"hidden_goal":     hiddenGoal.ID,
		"compaction_tail": compTailUser.ID,
		"missing":         999_999,
	} {
		_, got, err := store.GetTranscriptPromptTurn(ctx, sess.ID, id)
		if err != nil {
			t.Fatalf("%s: unexpected err %v", name, err)
		}
		if len(got) != 0 {
			t.Fatalf("%s: expected empty turn, got %+v", name, got)
		}
	}

	// Physical row cap fails explicitly with ErrTurnTooLarge.
	origRows := promptnav.JumpMaxPhysicalRows
	promptnav.JumpMaxPhysicalRows = 3
	t.Cleanup(func() { promptnav.JumpMaxPhysicalRows = origRows })
	if _, _, err := store.GetTranscriptPromptTurn(ctx, sess.ID, u1.ID); !errors.Is(err, promptnav.ErrTurnTooLarge) {
		t.Fatalf("over-row-cap turn err=%v, want ErrTurnTooLarge", err)
	}
	promptnav.JumpMaxPhysicalRows = origRows

	// Byte cap fails explicitly with ErrTurnTooLarge.
	origBytes := promptnav.JumpMaxDecodedBytes
	promptnav.JumpMaxDecodedBytes = 60
	t.Cleanup(func() { promptnav.JumpMaxDecodedBytes = origBytes })
	if _, _, err := store.GetTranscriptPromptTurn(ctx, sess.ID, u1.ID); !errors.Is(err, promptnav.ErrTurnTooLarge) {
		t.Fatalf("over-byte-cap turn err=%v, want ErrTurnTooLarge", err)
	}
	promptnav.JumpMaxDecodedBytes = origBytes

	// Malformed parts JSON inside the turn returns an explicit decode error (never swallowed).
	if _, err := store.db.ExecContext(ctx, "UPDATE messages SET parts = '{malformed' WHERE id = ?", a2.ID); err != nil {
		t.Fatalf("corrupt parts: %v", err)
	}
	if _, _, err := store.GetTranscriptPromptTurn(ctx, sess.ID, u2.ID); err == nil {
		t.Fatal("malformed parts JSON inside turn was silently swallowed")
	}
}
