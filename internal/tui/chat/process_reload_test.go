package chat

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/session/promptnav"
	"github.com/term-llm/term-llm/internal/ui"
)

func TestReloadCheckpointPreservesDraftAndOriginalUserTurn(t *testing.T) {
	m := newTestChatModel(false)
	m.EnableProcessReload()
	m.textarea.SetValue("unsent draft")
	saved := &core.Continuation{Turn: 2, Request: core.Request{Messages: []core.Message{core.SystemText("system"), core.UserText("original request"), core.AssistantText("Hello")}}, Pending: []core.ToolCall{{ID: "next", Name: "shell", Arguments: json.RawMessage(`{"command":"true"}`)}}}
	m.suspendForReload(saved)
	if m.streaming || m.reloadContinuation != saved {
		t.Fatal("checkpoint not parked")
	}
	reply := make(chan ReloadInspection, 1)
	m.inspectReload(ReloadInspectMsg{Context: context.Background(), Reply: reply})
	inspected := <-reply
	if inspected.Err != nil {
		t.Fatal(inspected.Err)
	}
	raw, err := json.Marshal(inspected.State)
	if err != nil {
		t.Fatal(err)
	}
	var state ReloadState
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	next := newTestChatModel(false)
	next.RestoreReloadState(state)
	if next.textarea.Value() != "unsent draft" || next.reloadContinuation == nil || len(next.reloadContinuation.Pending) != 1 {
		t.Fatal("lost composer or execution cursor")
	}
	users := 0
	for _, message := range next.messages {
		if message.Role == core.RoleUser {
			users++
		}
	}
	if users != 1 || len(next.messages) != 2 {
		t.Fatalf("restoration inserted or lost messages: %+v", next.messages)
	}
	if next.reloadContinuation.Turn != 2 {
		t.Fatal("turn budget reset")
	}
}

func TestReloadContinuationDoesNotHideCancelledToolOnDone(t *testing.T) {
	m := newTestChatModel(true)
	m.width, m.height = 100, 30
	store, err := session.NewStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m.store = store
	ctx := context.Background()
	if err := store.Create(ctx, m.sess); err != nil {
		t.Fatal(err)
	}
	history := []core.Message{
		core.UserText("sleep for 60 seconds"),
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "sleep-call", Name: "shell", Arguments: json.RawMessage(`{"command":"sleep 60","description":"Sleep for 60 seconds"}`)}}}},
		core.ToolErrorMessage("sleep-call", "shell", "Error: context canceled", nil),
	}
	for i, msg := range history {
		if err := store.AddMessage(ctx, m.sess.ID, session.NewMessage(m.sess.ID, msg, i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.reloadMessagesFromStore(ctx); err != nil {
		t.Fatal(err)
	}
	m.RestoreReloadState(ReloadState{Continuation: &core.Continuation{Request: core.Request{Messages: history}, Turn: 1}})
	// Preparing the continuation must not claim its suffix-only tracker covers
	// the persisted tool batch. No provider call is needed to exercise rendering.
	m.resumeAfterReload()
	defer m.releaseStreamCancelFunc()
	const answer = "The sleep was interrupted before completion."
	m.tracker.AddTextSegment(answer, m.width)
	if err := store.AddMessage(ctx, m.sess.ID, session.NewMessage(m.sess.ID, core.AssistantText(answer), len(history))); err != nil {
		t.Fatal(err)
	}
	m.Update(streamEventMsg{event: ui.DoneEvent(0), generation: m.streamGeneration})
	rendered := ui.StripANSI(m.renderHistory() + m.viewCache.completedStream)
	if !strings.Contains(rendered, "shell") || !strings.Contains(rendered, answer) {
		t.Fatalf("hot reload hid saved tool or answer: %s", rendered)
	}
	if strings.Count(rendered, answer) != 1 {
		t.Fatalf("duplicated resumed answer: %s", rendered)
	}
	if m.viewCache.completedStream != "" {
		t.Fatal("suffix tracker replaced the persisted turn")
	}
}

func TestSuspendForReloadPreservesCompactedTailAndDiscardsPartialOnly(t *testing.T) {
	for _, tc := range []struct {
		name           string
		withCommitted  bool
		withPartial    bool
		genuineSystem  bool
		providerSystem string
	}{
		{name: "compacted-no-partial", providerSystem: "selected prompt"},
		{name: "compacted-partial-and-committed-turn", withCommitted: true, withPartial: true, providerSystem: "selected prompt"},
		{name: "genuine-system-with-partial", withPartial: true, genuineSystem: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()

			m := newTestChatModel(true)
			m.store = store
			m.sess = &session.Session{ID: session.NewID(), Provider: "mock", Model: "mock-model", Mode: session.ModeChat, Origin: session.OriginTUI, CompactionSeq: -1}
			if err := store.Create(ctx, m.sess); err != nil {
				t.Fatal(err)
			}

			var wantPrompts []string
			wantTails, wantSystems := 0, 0
			if tc.genuineSystem {
				if err := store.ReplaceMessages(ctx, m.sess.ID, []session.Message{*session.NewMessage(m.sess.ID, core.SystemText("durable system prompt"), 0)}); err != nil {
					t.Fatal(err)
				}
				wantSystems = 1
			} else {
				archive := []core.Message{core.UserText("earlier question"), core.AssistantText("earlier answer")}
				retained := []core.Message{core.UserText("keep this question"), core.AssistantText("retained answer")}
				var rows []session.Message
				for i, msg := range append(archive, retained...) {
					rows = append(rows, *session.NewMessage(m.sess.ID, msg, i))
				}
				if err := store.ReplaceMessages(ctx, m.sess.ID, rows); err != nil {
					t.Fatal(err)
				}
				compact := []core.Message{core.UserText(engine.SummaryPrefix + "summary"), core.AssistantText(engine.CompactionAckText)}
				if _, _, m.sess, err = session.ApplyCompaction(ctx, store, m.sess, nil, &engine.CompactionResult{NewMessages: append(compact, retained...)}); err != nil {
					t.Fatal(err)
				}
				wantPrompts, wantTails = []string{"earlier question", "keep this question"}, 3
			}

			newUser := core.UserText("new question")
			newUser.AuthorID, newUser.ClientMessageID = "author-bob", "tui-client-1"
			if err := store.AddMessage(ctx, m.sess.ID, session.NewMessage(m.sess.ID, newUser, -1)); err != nil {
				t.Fatal(err)
			}
			if err := store.IncrementUserTurns(ctx, m.sess.ID); err != nil {
				t.Fatal(err)
			}
			wantPrompts = append(wantPrompts, "new question")
			if tc.withCommitted {
				call := &core.ToolCall{ID: "c1", Name: "shell", Arguments: json.RawMessage(`{"command":"true"}`)}
				if err := store.AddMessage(ctx, m.sess.ID, session.NewMessage(m.sess.ID, core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: call}}}, -1)); err != nil {
					t.Fatal(err)
				}
				if err := store.AddMessage(ctx, m.sess.ID, session.NewMessage(m.sess.ID, core.ToolResultMessage("c1", "shell", "ok", nil), -1)); err != nil {
					t.Fatal(err)
				}
			}

			beforeMeta, err := store.Get(ctx, m.sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			beforeActive, err := session.LoadActiveMessages(ctx, store, beforeMeta)
			if err != nil {
				t.Fatal(err)
			}
			if tc.withPartial {
				partial := session.NewMessage(m.sess.ID, core.AssistantText("provisional partial"), -1)
				if err := store.AddMessage(ctx, m.sess.ID, partial); err != nil {
					t.Fatal(err)
				}
				m.pendingMu.Lock()
				m.pendingAssistantMsgID = partial.ID
				m.pendingAssistantSnapshot = core.AssistantText("provisional partial")
				m.pendingAssistantSnapshotSet = true
				m.pendingMu.Unlock()
			}

			reqMsgs := make([]core.Message, 0, len(beforeActive)+1)
			if tc.providerSystem != "" {
				reqMsgs = append(reqMsgs, core.SystemText(tc.providerSystem))
			}
			for _, row := range beforeActive {
				if row.Role == core.RoleSystem && tc.providerSystem == "" {
					continue
				}
				reqMsgs = append(reqMsgs, row.ToLLMMessage())
			}
			saved := &core.Continuation{Turn: 1, DiscardPartial: true, Request: core.Request{Messages: reqMsgs}}
			// Mirror real engine ordering: EventAttemptDiscard precedes EventError(SuspendedError).
			m.streaming = true
			updated, _ := m.Update(streamEventMsg{event: ui.AttemptDiscardEvent(), generation: m.streamGeneration})
			m = updated.(*Model)
			updated, _ = m.Update(streamEventMsg{event: ui.ErrorEvent(&engine.SuspendedError{Continuation: saved}), generation: m.streamGeneration})
			m = updated.(*Model)

			afterMeta, err := store.Get(ctx, m.sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			afterActive, err := session.LoadActiveMessages(ctx, store, afterMeta)
			if err != nil {
				t.Fatal(err)
			}
			if m.reloadContinuation != saved || afterMeta.UserTurns != beforeMeta.UserTurns || len(afterActive) != len(beforeActive) {
				t.Fatalf("after suspend: turns=%d (want %d), active=%d (want %d)", afterMeta.UserTurns, beforeMeta.UserTurns, len(afterActive), len(beforeActive))
			}
			tails, systems := 0, 0
			for i, prev := range beforeActive {
				got := afterActive[i]
				if got.ID != prev.ID || got.CompactionTail != prev.CompactionTail || got.Role != prev.Role || got.AuthorID != prev.AuthorID || got.ClientMessageID != prev.ClientMessageID {
					t.Fatalf("row %d mutated: got %+v, want %+v", i, got, prev)
				}
				if got.CompactionTail {
					tails++
				}
				if got.Role == core.RoleSystem {
					systems++
				}
			}
			page, err := store.GetTranscriptPrompts(ctx, m.sess.ID, promptnav.Query{})
			if err != nil {
				t.Fatal(err)
			}
			gotPrompts := make([]string, len(page.Prompts))
			for i, p := range page.Prompts {
				gotPrompts[i] = p.Snippet
			}
			if tails != wantTails || systems != wantSystems || !slices.Equal(gotPrompts, wantPrompts) {
				t.Fatalf("tails=%d/%d systems=%d/%d prompts=%q/%q", tails, wantTails, systems, wantSystems, gotPrompts, wantPrompts)
			}
		})
	}
}
