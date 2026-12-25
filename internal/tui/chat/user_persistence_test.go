package chat

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/skills"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

// setUserRowsRejected makes the session database at path refuse, or accept
// again, every user-row insert, as a full disk or a lost lock would.
func setUserRowsRejected(t *testing.T, path string, rejected bool) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	must.NoErr(t, err)
	defer db.Close()
	stmt := `DROP TRIGGER reject_user_rows`
	if rejected {
		stmt = `CREATE TRIGGER reject_user_rows BEFORE INSERT ON messages WHEN NEW.role = 'user' BEGIN SELECT RAISE(ABORT,'injected user row failure'); END`
	}
	must.NoErr(t, must.ErrOf(db.Exec(stmt)))
}

func storedRoles(t *testing.T, store *session.SQLiteStore, sessionID string) []core.Role {
	t.Helper()
	messages, err := store.GetMessages(context.Background(), sessionID, 0, 0)
	must.NoErr(t, err)
	roles := make([]core.Role, 0, len(messages))
	for _, message := range messages {
		roles = append(roles, message.Role)
	}
	return roles
}

// assertTurnRefused checks that a refused turn started nothing, explained
// itself, and left the transcript and turn count as they were.
func assertTurnRefused(t *testing.T, model *Model, store *session.SQLiteStore, wantMessages int) {
	t.Helper()
	if lease := model.pendingTurnLease.Load(); lease != nil {
		t.Cleanup(func() { model.releaseTurnLease(lease, session.ResponseRunCancelled) })
	}
	if model.streaming {
		t.Error("turn started streaming although its user message was not stored")
	}
	if model.footerMessage == "" {
		t.Error("no footer error explains why the message was not sent")
	}
	if len(model.messages) != wantMessages {
		t.Errorf("in-memory messages = %d, want %d", len(model.messages), wantMessages)
	}
	stored, err := store.Get(context.Background(), model.SessionID())
	must.NoErr(t, err)
	if stored.UserTurns != 0 {
		t.Errorf("user turns = %d, want 0 for an unstored user message", stored.UserTurns)
	}
	if owners := runningTurnOwners(t, store, model.SessionID()); len(owners) != 0 {
		t.Errorf("refused turn left running turns %v", owners)
	}
}

// A TUI turn whose user message was never stored must not start: the answer
// would belong to a turn that is missing when the session is resumed. The
// draft stays in the composer so nothing the user typed is lost either.
func TestSendMessageRefusedWhenUserMessageIsNotPersisted(t *testing.T) {
	m, store, path := newTurnLeaseTestModelWithHistory(t, true)
	provider := mockprovider.NewMockProvider("mock").AddTextResponse("an answer for a lost turn")
	m.provider = provider
	m.engine = engine.NewEngine(provider, nil)
	manager := NewMainRunManager(context.Background())
	t.Cleanup(func() { manager.Close(time.Second) })
	m.SetMainRunManager(manager)
	setUserRowsRejected(t, path, true)

	m.setTextareaValue("please answer")
	updated, _ := m.sendMessage("please answer")
	model := updated.(*Model)

	assertTurnRefused(t, model, store, 1)
	if got := model.textarea.Value(); got != "please answer" {
		t.Errorf("composer = %q, want the unsent draft", got)
	}
}

// The rows that open a turn commit with its user row or not at all. A refused
// first turn must not leave its system prompt shown but unsaved, or a retry
// would skip writing it and the session would lose it for good.
func TestRefusedFirstTurnKeepsItsOpeningRowsForTheRetry(t *testing.T) {
	m, store, path := newTurnLeaseTestModelWithHistory(t, false)
	m.config.Chat.Instructions = "answer briefly"
	setUserRowsRejected(t, path, true)

	updated, _ := m.sendMessage("please answer")
	model := updated.(*Model)
	assertTurnRefused(t, model, store, 0)
	if roles := storedRoles(t, store, m.SessionID()); len(roles) != 0 {
		t.Fatalf("refused turn stored rows %v", roles)
	}

	setUserRowsRejected(t, path, false)
	updated, _ = model.sendMessage("please answer")
	model = updated.(*Model)
	if lease := model.pendingTurnLease.Load(); lease == nil {
		t.Fatalf("retry was refused: footer=%q", model.footerMessage)
	} else {
		t.Cleanup(func() { model.releaseTurnLease(lease, session.ResponseRunCancelled) })
	}
	roles := storedRoles(t, store, m.SessionID())
	if len(roles) != 2 || roles[0] != core.RoleSystem || roles[1] != core.RoleUser {
		t.Fatalf("stored roles after retry = %v, want [system user]", roles)
	}
}

// A refused skill turn must not leave the skill's instructions in the
// transcript or its tool scope applied to the next, unrelated turn.
func TestRefusedSkillTurnLeavesNoSkillBehind(t *testing.T) {
	registry := chatTestSkillRegistry(t, map[string]string{
		"helper": `---
name: helper
description: Use a helper
allowed-tools: scoped_helper
tools:
  - name: scoped_helper
    description: Scoped helper
    script: scripts/helper.sh
---
Use the helper.
`,
	})
	toolConfig := tools.DefaultToolConfig()
	localRegistry, err := tools.NewLocalToolRegistry(&toolConfig, nil, nil)
	must.NoErr(t, err)
	m, store, path := newTurnLeaseTestModelWithHistory(t, true)
	m.toolMgr = &tools.ToolManager{Registry: localRegistry}
	activation, err := skills.NewActivator(registry).Activate(skills.ActivationRequest{Name: "helper", Origin: skills.SkillActivationUser})
	must.NoErr(t, err)
	setUserRowsRejected(t, path, true)

	updated, _ := m.executeMainSkillActivation(activation, "/helper")
	model := updated.(*Model)
	assertTurnRefused(t, model, store, 1)
	if roles := storedRoles(t, store, m.SessionID()); len(roles) != 1 {
		t.Errorf("refused skill turn stored rows %v, want only the loaded user row", roles)
	}
	if model.pendingSkillActivation != nil || model.skillFilterPending {
		t.Error("refused skill turn left its activation or tool filter pending")
	}
	if _, ok := model.engine.Tools().Get("scoped_helper"); ok {
		t.Error("refused skill turn left its tool registered")
	}
}

// A direct shell result is a user turn too: it must not reach the model unless
// it is stored. The command already ran, so its result stays in the composer
// and Enter sends it without running the command again.
func TestDirectShellResultRefusedWhenNotPersisted(t *testing.T) {
	m, store, path := newTurnLeaseTestModelWithHistory(t, true)
	setUserRowsRejected(t, path, true)
	const result = "$ ls\nREADME.md\n[exit status: 0]"

	updated, _ := m.sendDirectShellResult("ls", result)
	model := updated.(*Model)
	assertTurnRefused(t, model, store, 1)
	draft := model.textarea.Value()
	if got := model.expandedPastePlaceholders(draft); got != result {
		t.Fatalf("composer after refusal expands to %q, want the shell result", got)
	}

	setUserRowsRejected(t, path, false)
	updated, _ = model.sendMessage(draft)
	model = updated.(*Model)
	if lease := model.pendingTurnLease.Load(); lease == nil {
		t.Fatalf("retry was refused: footer=%q", model.footerMessage)
	} else {
		t.Cleanup(func() { model.releaseTurnLease(lease, session.ResponseRunCancelled) })
	}
	messages, err := store.GetMessages(context.Background(), m.SessionID(), 0, 0)
	must.NoErr(t, err)
	if last := messages[len(messages)-1]; last.Role != core.RoleUser || last.TextContent != result {
		t.Fatalf("retried row = %s %q, want the shell result", last.Role, last.TextContent)
	}
}

// A shell result that completes while another process owns the session's turn
// must not be written into that turn.
func TestDirectShellResultRefusedWhileAnotherProcessOwnsTheTurn(t *testing.T) {
	m, store := newTurnLeaseTestModel(t)
	admitForeignTurn(t, store, m.SessionID())

	updated, _ := m.sendDirectShellResult("ls", "$ ls\nREADME.md\n[exit status: 0]")
	model := updated.(*Model)
	if model.streaming {
		t.Fatal("shell result started a turn another process owns")
	}
	if roles := storedRoles(t, store, m.SessionID()); len(roles) != 1 {
		t.Fatalf("stored rows = %v, want only the loaded user row", roles)
	}
	if model.textarea.Value() == "" {
		t.Fatal("refused shell result was not kept in the composer")
	}
}

type leaseLostStore struct {
	session.ServeResponseLifecycleStore
}

func (leaseLostStore) FinalizeResponseRun(context.Context, session.ResponseRunTerminal) (session.AttentionState, error) {
	return session.AttentionState{}, session.ErrResponseRunLeaseLost
}

// Releasing a lease another process took over must not adopt that process's
// writes as this one's: the next turn would run on a stale transcript.
func TestReleasingALostLeaseDoesNotAdoptForeignWrites(t *testing.T) {
	m, store, _ := newTurnLeaseTestModelWithHistory(t, true)
	if _, observed := transcriptRevOf(context.Background(), store, m.SessionID()); !observed {
		t.Fatal("test session has no transcript revision to adopt")
	}
	noted := false
	lease := &turnLease{store: leaseLostStore{store}, indexer: store, sessionID: m.SessionID(), stop: make(chan struct{}),
		noteRev: func(string, int64) { noted = true }}
	lease.release(session.ResponseRunCancelled)
	if noted {
		t.Fatal("a lost lease recorded the current transcript revision as this process's own")
	}
}
