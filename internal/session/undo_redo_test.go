package session

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	planpkg "github.com/term-llm/term-llm/internal/plan"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func newUndoRedoSQLiteStore(t *testing.T) (*SQLiteStore, string) {
	t.Helper()
	path := seedSessionTestDB(t, filepath.Join(t.TempDir(), "sessions.db"))
	store, err := NewSQLiteStore(Config{Enabled: true, Path: path})
	must.NoErr(t, err, "NewSQLiteStore")
	return store, path
}

func addUndoRedoMessage(t *testing.T, store *SQLiteStore, sessionID string, msg core.Message, at time.Time) Message {
	t.Helper()
	stored := NewMessage(sessionID, msg, -1)
	stored.CreatedAt = at
	must.NoErr(t, store.AddMessage(context.Background(), sessionID, stored), "AddMessage")
	return *stored
}

func applyUndoRedo(t *testing.T, store *SQLiteStore, sessionID string, redo bool) TranscriptMutationResult {
	t.Helper()
	ctx := context.Background()
	state, err := store.TranscriptMutationState(ctx, sessionID)
	must.NoErr(t, err, "TranscriptMutationState")
	var result TranscriptMutationResult
	if redo {
		result, err = store.RedoLastUserTurn(ctx, sessionID, state)
	} else {
		result, err = store.UndoLastUserTurn(ctx, sessionID, state)
	}
	if err != nil {
		t.Fatalf("%s: %v", map[bool]string{false: "UndoLastUserTurn", true: "RedoLastUserTurn"}[redo], err)
	}
	return result
}

func redoStackCount(t *testing.T, store *SQLiteStore, sessionID string) int {
	t.Helper()
	var count int
	must.NoErr(t, store.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM session_redo WHERE session_id = ?`, sessionID).Scan(&count), "count redo stack")
	return count
}

func transcriptText(t *testing.T, store *SQLiteStore, sessionID string) []string {
	t.Helper()
	messages, err := store.GetMessages(context.Background(), sessionID, 0, 0)
	must.NoErr(t, err, "GetMessages")
	texts := make([]string, len(messages))
	for i := range messages {
		texts[i] = messages[i].TextContent
	}
	return texts
}

func TestSQLiteUndoRedoShrinksAndExactlyRestoresTranscriptAcrossRestart(t *testing.T) {
	store, path := newUndoRedoSQLiteStore(t)
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test", Mode: ModeChat, TitleSource: TitleSourceGenerated,
		GeneratedShortTitle: "Generated", GeneratedLongTitle: "Generated conversation", TitleBasisMsgSeq: 3,
		TitleGeneratedAt: time.Date(2026, 8, 3, 10, 0, 0, 0, time.UTC)}
	must.NoErr(t, store.Create(ctx, sess), "Create")
	base := time.Date(2026, 8, 3, 11, 0, 0, 0, time.UTC)
	addUndoRedoMessage(t, store, sess.ID, core.UserText("first"), base)
	must.NoErr(t, store.IncrementUserTurns(ctx, sess.ID))
	addUndoRedoMessage(t, store, sess.ID, core.AssistantText("first answer"), base.Add(time.Second))
	latest := core.UserText("second exact prompt")
	latest.ClientMessageID = "client_second"
	addUndoRedoMessage(t, store, sess.ID, latest, base.Add(2*time.Second))
	must.NoErr(t, store.IncrementUserTurns(ctx, sess.ID))
	assistant := core.AssistantText("second answer")
	assistant.ResponseID = "resp_second"
	assistant.AssistantSegmentOrdinal = 0
	addUndoRedoMessage(t, store, sess.ID, assistant, base.Add(3*time.Second))
	addUndoRedoMessage(t, store, sess.ID, core.Message{Role: core.RoleEvent, Parts: []core.Part{{Type: core.PartText, Text: "tail event"}}}, base.Add(4*time.Second))

	must.NoErr(t, store.UpdateContextEstimate(ctx, sess.ID, 200, 4, 2048))
	before, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages before")
	state, err := store.TranscriptMutationState(ctx, sess.ID)
	must.NoErr(t, err, "TranscriptMutationState")
	result, err := store.UndoLastUserTurn(ctx, sess.ID, state)
	must.NoErr(t, err, "UndoLastUserTurn")
	if result.UserText != "second exact prompt" {
		t.Fatalf("undo user text = %q", result.UserText)
	}
	afterUndo, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages after undo")
	if len(afterUndo) != 2 {
		t.Fatalf("transcript length after undo = %d, want 2", len(afterUndo))
	}
	if result.Rev != state.Rev+1 || result.HeadID != afterUndo[len(afterUndo)-1].ID {
		t.Fatalf("undo state = %+v, before = %+v", result.TranscriptMutationState, state)
	}
	refreshed, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get session after undo")
	if refreshed.UserTurns != 2 || refreshed.Summary != "first" || refreshed.LastTotalTokens != 0 || refreshed.LastContextWindow != 0 || refreshed.TitleSource == TitleSourceGenerated {
		t.Fatalf("derived metadata was not reconciled without decreasing user turns: %+v", refreshed)
	}
	must.NoErr(t, store.Close(), "Close")

	store, err = NewSQLiteStore(Config{Enabled: true, Path: path})
	must.NoErr(t, err, "reopen store")
	defer store.Close()
	restartState, err := store.TranscriptMutationState(ctx, sess.ID)
	must.NoErr(t, err, "state after restart")
	redo, err := store.RedoLastUserTurn(ctx, sess.ID, restartState)
	must.NoErr(t, err, "RedoLastUserTurn after restart")
	afterRedo, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages after redo")
	if !reflect.DeepEqual(afterRedo, before) {
		t.Fatalf("redo transcript differs\n got: %#v\nwant: %#v", afterRedo, before)
	}
	if redo.Rev != restartState.Rev+1 || redo.HeadID != before[len(before)-1].ID {
		t.Fatalf("redo state = %+v, undo state = %+v", redo.TranscriptMutationState, restartState)
	}
	refreshed, err = store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get session after redo")
	if refreshed.UserTurns != 2 || refreshed.Summary != "first" || refreshed.GeneratedShortTitle != "Generated" || refreshed.TitleSource != TitleSourceGenerated {
		t.Fatalf("redo metadata was not restored: %+v", refreshed)
	}
}

func TestSQLiteUndoRedoMultipleTurnsRoundTripInLIFOOrderAcrossRestart(t *testing.T) {
	store, path := newUndoRedoSQLiteStore(t)
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess))
	base := time.Date(2026, 8, 3, 14, 0, 0, 0, time.UTC)
	addUndoRedoMessage(t, store, sess.ID, core.UserText("turn B"), base)
	addUndoRedoMessage(t, store, sess.ID, core.AssistantText("answer B"), base.Add(time.Second))
	addUndoRedoMessage(t, store, sess.ID, core.UserText("turn A"), base.Add(2*time.Second))
	addUndoRedoMessage(t, store, sess.ID, core.AssistantText("answer A"), base.Add(3*time.Second))
	before, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err)

	firstUndo := applyUndoRedo(t, store, sess.ID, false)
	if firstUndo.UserText != "turn A" || !reflect.DeepEqual(transcriptText(t, store, sess.ID), []string{"turn B", "answer B"}) {
		t.Fatalf("first undo result=%+v transcript=%q", firstUndo, transcriptText(t, store, sess.ID))
	}
	secondUndo := applyUndoRedo(t, store, sess.ID, false)
	if secondUndo.UserText != "turn B" || len(transcriptText(t, store, sess.ID)) != 0 || redoStackCount(t, store, sess.ID) != 2 {
		t.Fatalf("second undo result=%+v transcript=%q stack=%d", secondUndo, transcriptText(t, store, sess.ID), redoStackCount(t, store, sess.ID))
	}
	must.NoErr(t, store.Close())

	store, err = NewSQLiteStore(Config{Enabled: true, Path: path})
	must.NoErr(t, err, "reopen store")
	defer store.Close()
	if redoStackCount(t, store, sess.ID) != 2 {
		t.Fatalf("redo stack did not survive reopen")
	}
	applyUndoRedo(t, store, sess.ID, true)
	if !reflect.DeepEqual(transcriptText(t, store, sess.ID), []string{"turn B", "answer B"}) || redoStackCount(t, store, sess.ID) != 1 {
		t.Fatalf("first redo restored wrong turn: transcript=%q stack=%d", transcriptText(t, store, sess.ID), redoStackCount(t, store, sess.ID))
	}
	applyUndoRedo(t, store, sess.ID, true)
	after, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err)
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("multi-level round trip differs\n got: %#v\nwant: %#v", after, before)
	}
	if redoStackCount(t, store, sess.ID) != 0 {
		t.Fatalf("redo stack count after full replay = %d, want 0", redoStackCount(t, store, sess.ID))
	}
}

func TestSQLiteAddMessageClearsEntireRedoStackAfterOneOrMultipleUndos(t *testing.T) {
	for _, undoCount := range []int{1, 2} {
		t.Run(fmt.Sprintf("undos_%d", undoCount), func(t *testing.T) {
			store, _ := newUndoRedoSQLiteStore(t)
			defer store.Close()
			ctx := context.Background()
			sess := &Session{ID: NewID(), Provider: "test", Model: "test", Mode: ModeChat}
			must.NoErr(t, store.Create(ctx, sess))
			base := time.Now()
			addUndoRedoMessage(t, store, sess.ID, core.UserText("first"), base)
			addUndoRedoMessage(t, store, sess.ID, core.AssistantText("first answer"), base.Add(time.Millisecond))
			addUndoRedoMessage(t, store, sess.ID, core.UserText("second"), base.Add(2*time.Millisecond))
			addUndoRedoMessage(t, store, sess.ID, core.AssistantText("second answer"), base.Add(3*time.Millisecond))
			for range undoCount {
				applyUndoRedo(t, store, sess.ID, false)
			}
			if got := redoStackCount(t, store, sess.ID); got != undoCount {
				t.Fatalf("redo stack count before continuation = %d, want %d", got, undoCount)
			}
			addUndoRedoMessage(t, store, sess.ID, core.UserText("ordinary continuation"), base.Add(time.Second))
			if got := redoStackCount(t, store, sess.ID); got != 0 {
				t.Fatalf("redo stack count after continuation = %d, want 0", got)
			}
			state, err := store.TranscriptMutationState(ctx, sess.ID)
			must.NoErr(t, err)
			if _, err := store.RedoLastUserTurn(ctx, sess.ID, state); !errors.Is(err, ErrNothingToRedo) {
				t.Fatalf("redo after ordinary continuation error = %v, want ErrNothingToRedo", err)
			}
		})
	}
}

func TestSQLiteUndoRedoInterleavingPreservesStackOrder(t *testing.T) {
	store, _ := newUndoRedoSQLiteStore(t)
	defer store.Close()
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess))
	base := time.Now()
	addUndoRedoMessage(t, store, sess.ID, core.UserText("turn B"), base)
	addUndoRedoMessage(t, store, sess.ID, core.AssistantText("answer B"), base.Add(time.Millisecond))
	addUndoRedoMessage(t, store, sess.ID, core.UserText("turn A"), base.Add(2*time.Millisecond))
	addUndoRedoMessage(t, store, sess.ID, core.AssistantText("answer A"), base.Add(3*time.Millisecond))
	want := []string{"turn B", "answer B", "turn A", "answer A"}

	applyUndoRedo(t, store, sess.ID, false) // undo A
	applyUndoRedo(t, store, sess.ID, false) // undo B
	applyUndoRedo(t, store, sess.ID, true)  // redo B
	if got := transcriptText(t, store, sess.ID); !reflect.DeepEqual(got, want[:2]) {
		t.Fatalf("after undo/undo/redo transcript=%q, want %q", got, want[:2])
	}
	applyUndoRedo(t, store, sess.ID, false) // undo B again
	applyUndoRedo(t, store, sess.ID, true)  // redo B
	applyUndoRedo(t, store, sess.ID, true)  // redo A
	if got := transcriptText(t, store, sess.ID); !reflect.DeepEqual(got, want) {
		t.Fatalf("interleaved round trip transcript=%q, want %q", got, want)
	}
}

func TestSQLiteUndoRedoOptimisticChecksAndMutationInvalidation(t *testing.T) {
	store, _ := newUndoRedoSQLiteStore(t)
	defer store.Close()
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")
	addUndoRedoMessage(t, store, sess.ID, core.UserText("one"), time.Now())
	state, err := store.TranscriptMutationState(ctx, sess.ID)
	must.NoErr(t, err)
	if _, err := store.UndoLastUserTurn(ctx, sess.ID, TranscriptMutationState{Rev: state.Rev - 1, HeadID: state.HeadID}); !errors.Is(err, ErrTranscriptConflict) {
		t.Fatalf("stale revision error = %v", err)
	}
	if _, err := store.UndoLastUserTurn(ctx, sess.ID, TranscriptMutationState{Rev: state.Rev, HeadID: state.HeadID + 1}); !errors.Is(err, ErrTranscriptConflict) {
		t.Fatalf("stale head error = %v", err)
	}
	undo, err := store.UndoLastUserTurn(ctx, sess.ID, state)
	must.NoErr(t, err)
	addUndoRedoMessage(t, store, sess.ID, core.UserText("replacement"), time.Now().Add(time.Second))
	current, err := store.TranscriptMutationState(ctx, sess.ID)
	must.NoErr(t, err)
	if _, err := store.RedoLastUserTurn(ctx, sess.ID, undo.TranscriptMutationState); !errors.Is(err, ErrTranscriptConflict) {
		t.Fatalf("stale redo error = %v", err)
	}
	if _, err := store.RedoLastUserTurn(ctx, sess.ID, current); !errors.Is(err, ErrNothingToRedo) {
		t.Fatalf("invalidated redo error = %v", err)
	}
}

func TestSQLiteOrdinaryTranscriptMutationsInvalidateRedo(t *testing.T) {
	mutations := map[string]func(*testing.T, context.Context, *SQLiteStore, string){
		"add": func(t *testing.T, ctx context.Context, store *SQLiteStore, sessionID string) {
			addUndoRedoMessage(t, store, sessionID, core.UserText("new turn"), time.Now())
		},
		"update": func(t *testing.T, ctx context.Context, store *SQLiteStore, sessionID string) {
			messages, err := store.GetMessages(ctx, sessionID, 0, 0)
			must.NoErr(t, err)
			messages[len(messages)-1].Parts = []core.Part{{Type: core.PartText, Text: "edited answer"}}
			messages[len(messages)-1].TextContent = "edited answer"
			must.NoErr(t, store.UpdateMessage(ctx, sessionID, &messages[len(messages)-1]))
		},
		"replace": func(t *testing.T, ctx context.Context, store *SQLiteStore, sessionID string) {
			messages, err := store.GetMessages(ctx, sessionID, 0, 0)
			must.NoErr(t, err)
			must.NoErr(t, store.ReplaceMessages(ctx, sessionID, messages))
		},
		"compact": func(t *testing.T, ctx context.Context, store *SQLiteStore, sessionID string) {
			summary := NewMessage(sessionID, core.UserText("[Context Compaction]\nsummary"), 0)
			must.NoErr(t, store.CompactMessages(ctx, sessionID, []Message{*summary}))
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			store, _ := newUndoRedoSQLiteStore(t)
			defer store.Close()
			ctx := context.Background()
			sess := &Session{ID: NewID(), Provider: "test", Model: "test", Mode: ModeChat}
			must.NoErr(t, store.Create(ctx, sess))
			addUndoRedoMessage(t, store, sess.ID, core.UserText("first"), time.Now())
			addUndoRedoMessage(t, store, sess.ID, core.AssistantText("answer"), time.Now().Add(time.Millisecond))
			addUndoRedoMessage(t, store, sess.ID, core.UserText("undo me"), time.Now().Add(2*time.Millisecond))
			state, err := store.TranscriptMutationState(ctx, sess.ID)
			must.NoErr(t, err)
			must.NoErr(t, must.ErrOf(store.UndoLastUserTurn(ctx, sess.ID, state)))
			mutate(t, ctx, store, sess.ID)
			current, err := store.TranscriptMutationState(ctx, sess.ID)
			must.NoErr(t, err)
			if _, err := store.RedoLastUserTurn(ctx, sess.ID, current); !errors.Is(err, ErrNothingToRedo) {
				t.Fatalf("redo after %s mutation error = %v", name, err)
			}
		})
	}
}

func TestSQLiteUndoPreservesCompactionBoundaryAndSkipsSyntheticUsers(t *testing.T) {
	store, _ := newUndoRedoSQLiteStore(t)
	defer store.Close()
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")
	base := time.Now()
	addUndoRedoMessage(t, store, sess.ID, core.UserText("old real prompt"), base)
	addUndoRedoMessage(t, store, sess.ID, core.AssistantText("old answer"), base.Add(time.Second))
	summary := NewMessage(sess.ID, core.UserText("[Context Compaction]\nsummary"), 0)
	ack := NewMessage(sess.ID, core.AssistantText("context loaded"), 1)
	tail := NewMessage(sess.ID, core.UserText("retained real-looking tail"), 2)
	tail.CompactionTail = true
	must.NoErr(t, store.CompactMessages(ctx, sess.ID, []Message{*summary, *ack, *tail}), "CompactMessages")
	compacted, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err)
	state, err := store.TranscriptMutationState(ctx, sess.ID)
	must.NoErr(t, err)
	if _, err := store.UndoLastUserTurn(ctx, sess.ID, state); !errors.Is(err, ErrNothingToUndo) {
		t.Fatalf("synthetic-only undo error = %v", err)
	}
	addUndoRedoMessage(t, store, sess.ID, core.UserText("post compact prompt"), base.Add(2*time.Second))
	addUndoRedoMessage(t, store, sess.ID, core.AssistantText("post compact answer"), base.Add(3*time.Second))
	state, _ = store.TranscriptMutationState(ctx, sess.ID)
	must.NoErr(t, must.ErrOf(store.UndoLastUserTurn(ctx, sess.ID, state)), "UndoLastUserTurn post compact")
	refreshed, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err)
	if refreshed.CompactionSeq != compacted.CompactionSeq || refreshed.CompactionCount != compacted.CompactionCount {
		t.Fatalf("compaction boundary changed from (%d,%d) to (%d,%d)", compacted.CompactionSeq, compacted.CompactionCount, refreshed.CompactionSeq, refreshed.CompactionCount)
	}
}

func TestSQLiteUndoReconcilesPlanAndClearsProviderState(t *testing.T) {
	store, _ := newUndoRedoSQLiteStore(t)
	defer store.Close()
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", ProviderKey: "test", Model: "test", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")
	firstPlan := `{"plan":[{"step":"first","status":"completed"}]}`
	secondPlan := `{"plan":[{"step":"second","status":"in_progress"}]}`
	addPlan := func(prompt, callID, args string, at time.Time) {
		addUndoRedoMessage(t, store, sess.ID, core.UserText(prompt), at)
		addUndoRedoMessage(t, store, sess.ID, core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: callID, Name: planpkg.ToolName, Arguments: []byte(args)}}}}, at.Add(time.Millisecond))
		addUndoRedoMessage(t, store, sess.ID, core.Message{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: callID, Name: planpkg.ToolName, Content: "ok"}}}}, at.Add(2*time.Millisecond))
	}
	addPlan("first prompt", "plan_1", firstPlan, time.Now())
	addPlan("second prompt", "plan_2", secondPlan, time.Now().Add(time.Second))
	secondSnapshot, err := planpkg.Parse([]byte(secondPlan))
	must.NoErr(t, err)
	must.NoErr(t, must.ErrOf(store.SavePlanSnapshot(ctx, sess.ID, secondSnapshot)))
	must.NoErr(t, store.SaveProviderState(ctx, sess.ID, "test", []byte(`{"continuation":"opaque"}`)))
	state, _ := store.TranscriptMutationState(ctx, sess.ID)
	undo, err := store.UndoLastUserTurn(ctx, sess.ID, state)
	must.NoErr(t, err)
	plan, version, err := store.LoadPlanSnapshot(ctx, sess.ID)
	must.NoErr(t, err)
	if version == 0 || len(plan.Plan) != 1 || plan.Plan[0].Step != "first" {
		t.Fatalf("plan after undo = %#v version=%d", plan, version)
	}
	providerState, err := store.LoadProviderState(ctx, sess.ID, "test")
	if err != nil || len(providerState) != 0 {
		t.Fatalf("provider state after undo = %q err=%v", providerState, err)
	}
	must.NoErr(t, must.ErrOf(store.RedoLastUserTurn(ctx, sess.ID, undo.TranscriptMutationState)))
	plan, version, err = store.LoadPlanSnapshot(ctx, sess.ID)
	must.NoErr(t, err)
	if version == 0 || len(plan.Plan) != 1 || plan.Plan[0].Step != "second" {
		t.Fatalf("plan after redo = %#v version=%d", plan, version)
	}
}

func TestSQLiteUndoCanonicalizesLongMultilineSummary(t *testing.T) {
	store, _ := newUndoRedoSQLiteStore(t)
	defer store.Close()
	ctx := context.Background()
	firstPrompt := strings.Repeat("long summary source ", 12) + "\nsecond line must never enter summary"
	wantSummary := TruncateSummary(firstPrompt)
	sess := &Session{ID: NewID(), Provider: "test", Model: "test", Mode: ModeChat, Summary: wantSummary}
	must.NoErr(t, store.Create(ctx, sess))
	base := time.Now()
	addUndoRedoMessage(t, store, sess.ID, core.UserText(firstPrompt), base)
	must.NoErr(t, store.IncrementUserTurns(ctx, sess.ID))
	addUndoRedoMessage(t, store, sess.ID, core.AssistantText("answer"), base.Add(time.Second))
	addUndoRedoMessage(t, store, sess.ID, core.UserText("undo me"), base.Add(2*time.Second))
	must.NoErr(t, store.IncrementUserTurns(ctx, sess.ID))

	state, err := store.TranscriptMutationState(ctx, sess.ID)
	must.NoErr(t, err)
	must.NoErr(t, must.ErrOf(store.UndoLastUserTurn(ctx, sess.ID, state)))
	refreshed, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err)
	if refreshed.Summary != wantSummary || strings.Contains(refreshed.Summary, "\n") || len(refreshed.Summary) > 100 {
		t.Fatalf("summary = %q, want canonical %q", refreshed.Summary, wantSummary)
	}
}

func TestSQLiteUndoSkipsWhitespacePrefixedCompactionMarker(t *testing.T) {
	store, _ := newUndoRedoSQLiteStore(t)
	defer store.Close()
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess))
	summary := NewMessage(sess.ID, core.UserText("\n\t \r[Context Compaction]\nsummary"), 0)
	must.NoErr(t, store.CompactMessages(ctx, sess.ID, []Message{*summary}))
	state, err := store.TranscriptMutationState(ctx, sess.ID)
	must.NoErr(t, err)
	if _, err := store.UndoLastUserTurn(ctx, sess.ID, state); !errors.Is(err, ErrNothingToUndo) {
		t.Fatalf("undo whitespace-prefixed compaction marker error = %v", err)
	}
	messages, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil || len(messages) != 1 {
		t.Fatalf("compaction marker was destructively selected: len=%d err=%v", len(messages), err)
	}
}

func TestSQLiteUndoPreservesEveryUserRowActivityAndMonotonicTurns(t *testing.T) {
	store, _ := newUndoRedoSQLiteStore(t)
	defer store.Close()
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess))
	base := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	addUndoRedoMessage(t, store, sess.ID, core.UserText("old real prompt"), base)
	must.NoErr(t, store.IncrementUserTurns(ctx, sess.ID))
	summary := NewMessage(sess.ID, core.UserText("[Context Compaction]\nsummary"), -1)
	summary.CreatedAt = base.Add(10 * time.Second)
	tail := NewMessage(sess.ID, core.UserText("retained tail"), -1)
	tail.CreatedAt = base.Add(11 * time.Second)
	tail.CompactionTail = true
	must.NoErr(t, store.CompactMessages(ctx, sess.ID, []Message{*summary, *tail}))
	addUndoRedoMessage(t, store, sess.ID, core.UserText("post-compaction prompt"), base.Add(20*time.Second))
	must.NoErr(t, store.IncrementUserTurns(ctx, sess.ID))
	state, err := store.TranscriptMutationState(ctx, sess.ID)
	must.NoErr(t, err)
	must.NoErr(t, must.ErrOf(store.UndoLastUserTurn(ctx, sess.ID, state)))
	refreshed, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err)
	if refreshed.UserTurns != 2 {
		t.Fatalf("UserTurns = %d, want increment-only value 2", refreshed.UserTurns)
	}
	var lastUserMessageAt time.Time
	must.NoErr(t, store.db.QueryRowContext(ctx, `SELECT last_user_message_at FROM sessions WHERE id = ?`, sess.ID).Scan(&lastUserMessageAt))
	if !lastUserMessageAt.Equal(tail.CreatedAt) {
		t.Fatalf("last_user_message_at = %v, want retained user row time %v", lastUserMessageAt, tail.CreatedAt)
	}
}

func TestSQLiteUndoConcurrentRequestsAllowOneWinner(t *testing.T) {
	store, _ := newUndoRedoSQLiteStore(t)
	defer store.Close()
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess))
	addUndoRedoMessage(t, store, sess.ID, core.UserText("race"), time.Now())
	state, err := store.TranscriptMutationState(ctx, sess.ID)
	must.NoErr(t, err)
	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			<-start
			_, err := store.UndoLastUserTurn(ctx, sess.ID, state)
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	var succeeded, conflicted int
	for err := range errs {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrTranscriptConflict):
			conflicted++
		default:
			t.Fatalf("concurrent undo error = %v", err)
		}
	}
	if succeeded != 1 || conflicted != 1 {
		t.Fatalf("concurrent undo results: succeeded=%d conflicted=%d", succeeded, conflicted)
	}
}

func TestSQLiteRedoConcurrentRequestsConsumeOnlyOneStackEntry(t *testing.T) {
	store, _ := newUndoRedoSQLiteStore(t)
	defer store.Close()
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess))
	base := time.Now()
	addUndoRedoMessage(t, store, sess.ID, core.UserText("turn B"), base)
	addUndoRedoMessage(t, store, sess.ID, core.AssistantText("answer B"), base.Add(time.Millisecond))
	addUndoRedoMessage(t, store, sess.ID, core.UserText("turn A"), base.Add(2*time.Millisecond))
	addUndoRedoMessage(t, store, sess.ID, core.AssistantText("answer A"), base.Add(3*time.Millisecond))
	applyUndoRedo(t, store, sess.ID, false)
	applyUndoRedo(t, store, sess.ID, false)
	state, err := store.TranscriptMutationState(ctx, sess.ID)
	must.NoErr(t, err)

	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			<-start
			_, err := store.RedoLastUserTurn(ctx, sess.ID, state)
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	var succeeded, conflicted int
	for err := range errs {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrTranscriptConflict):
			conflicted++
		default:
			t.Fatalf("concurrent redo error = %v", err)
		}
	}
	if succeeded != 1 || conflicted != 1 {
		t.Fatalf("concurrent redo results: succeeded=%d conflicted=%d", succeeded, conflicted)
	}
	if got := transcriptText(t, store, sess.ID); !reflect.DeepEqual(got, []string{"turn B", "answer B"}) {
		t.Fatalf("concurrent redo restored transcript=%q", got)
	}
	if got := redoStackCount(t, store, sess.ID); got != 1 {
		t.Fatalf("concurrent redo stack count=%d, want 1", got)
	}
	applyUndoRedo(t, store, sess.ID, true)
	if got := transcriptText(t, store, sess.ID); !reflect.DeepEqual(got, []string{"turn B", "answer B", "turn A", "answer A"}) {
		t.Fatalf("remaining redo transcript=%q", got)
	}
}

func TestSQLiteMigration44CreatesOrderedRedoStack(t *testing.T) {
	store, path := newUndoRedoSQLiteStore(t)
	must.NoErr(t, must.ErrOf(store.db.Exec(`DROP TABLE session_redo; UPDATE schema_version SET version = 43`)), "seed version 43 schema")
	must.NoErr(t, store.Close())
	store, err := NewSQLiteStore(Config{Enabled: true, Path: path})
	must.NoErr(t, err, "migrate version 43 store")
	defer store.Close()

	var version int
	if err := store.db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("schema version=%d err=%v, want %d", version, err, schemaVersion)
	}
	rows, err := store.db.Query(`PRAGMA table_info(session_redo)`)
	must.NoErr(t, err)
	defer rows.Close()
	columns := map[string]int{}
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		must.NoErr(t, rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey))
		columns[name] = primaryKey
	}
	must.NoErr(t, rows.Err())
	if columns["session_id"] != 1 || columns["stack_pos"] != 2 {
		t.Fatalf("redo stack primary key columns=%v", columns)
	}
	if _, ok := columns["undo_rev"]; ok {
		t.Fatalf("obsolete per-entry undo revision survived migration: %v", columns)
	}
	if _, ok := columns["head_id"]; ok {
		t.Fatalf("obsolete per-entry head id survived migration: %v", columns)
	}
}

func TestSQLiteRedoStackCascadesWhenSessionDeleted(t *testing.T) {
	store, _ := newUndoRedoSQLiteStore(t)
	defer store.Close()
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess))
	base := time.Now()
	addUndoRedoMessage(t, store, sess.ID, core.UserText("delete first"), base)
	addUndoRedoMessage(t, store, sess.ID, core.AssistantText("first answer"), base.Add(time.Millisecond))
	addUndoRedoMessage(t, store, sess.ID, core.UserText("delete second"), base.Add(2*time.Millisecond))
	applyUndoRedo(t, store, sess.ID, false)
	applyUndoRedo(t, store, sess.ID, false)
	if count := redoStackCount(t, store, sess.ID); count != 2 {
		t.Fatalf("redo entries before delete count=%d, want 2", count)
	}
	must.NoErr(t, store.Delete(ctx, sess.ID))
	if count := redoStackCount(t, store, sess.ID); count != 0 {
		t.Fatalf("redo entries after cascade count=%d, want 0", count)
	}
}

func TestSQLiteUndoReportsAttachmentsOmittedFromComposer(t *testing.T) {
	store, _ := newUndoRedoSQLiteStore(t)
	defer store.Close()
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess))
	message := core.UserText("describe this")
	message.Parts = append(message.Parts, core.Part{Type: core.PartImage, ImageData: &core.ToolImageData{MediaType: "image/png", Base64: "aGVsbG8="}})
	addUndoRedoMessage(t, store, sess.ID, message, time.Now())
	state, err := store.TranscriptMutationState(ctx, sess.ID)
	must.NoErr(t, err)
	result, err := store.UndoLastUserTurn(ctx, sess.ID, state)
	must.NoErr(t, err)
	if !result.AttachmentsOmitted || result.UserText != "describe this" {
		t.Fatalf("undo result = %+v, want text with attachment warning", result)
	}
}
