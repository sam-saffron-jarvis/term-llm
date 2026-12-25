package chat

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	codetool "github.com/term-llm/term-llm/internal/codemode/tool"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
	"github.com/term-llm/term-llm/internal/ui"
)

func TestScriptStatusLineFitsAndFilters(t *testing.T) {
	m := newTestChatModel(false)
	m.backgroundRunCount = 2
	m.width = 120
	base := ui.StripANSI(m.renderStatusLine())
	cells := []core.CodeModeCellSummary{
		{Live: true, Status: "running", Label: "Check volume transfer progress"},
		{Live: true, Status: "quarantined", Label: "Quarantined"},
		{Live: true, Status: "cancelling", RecallExpired: true, Label: "Expired"},
		{Status: "completed", Label: "Finished"},
	}
	m.scriptStatus.Refresh(cells)
	full := base + " · 1 script · Check volume transfer progress"
	short := base + " · 1 script"
	t.Log(full)
	for _, want := range []string{full, short, base} {
		m.width = lipgloss.Width(want)
		if got := ui.StripANSI(m.renderStatusLine()); got != want {
			t.Fatalf("width %d: got %q, want %q", m.width, got, want)
		}
	}

	m.scriptStatus.Refresh(append(cells,
		core.CodeModeCellSummary{Live: true, Status: "waiting_calls"},
		core.CodeModeCellSummary{Live: true, Status: "awaiting_approval"},
	))
	multi := base + " · 3 scripts"
	t.Log(multi)
	for _, want := range []string{multi, base} {
		m.width = lipgloss.Width(want)
		if got := ui.StripANSI(m.renderStatusLine()); got != want {
			t.Fatalf("width %d: got %q, want %q", m.width, got, want)
		}
	}
}

func TestScriptStatusRefreshesOnLifecycleToolEnd(t *testing.T) {
	h, _ := scriptStatusHarness(t)
	const id = "lifecycle"
	spawnStatusCell(t, h, id, "Check tool lifecycle")
	for _, tool := range []string{tools.CodeExecToolName, tools.CodeWaitToolName, tools.CodeCancelToolName} {
		t.Run(tool, func(t *testing.T) {
			m := newTestChatModel(true)
			m.width, m.height = 120, 40
			m.sess.ID = id
			m.replaceEngine(h.Engine)
			assertScriptStatusLabel(t, m, "")
			m.Update(streamEventMsg{event: ui.ToolEndEvent("call", tool, "", true)})
			assertScriptStatusLabel(t, m, "Check tool lifecycle")
		})
	}
}

func TestScriptStatusViewOnlyReadsSnapshotAndPollStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTestChatModel(true)
		m.width, m.height = 120, 40
		h, release := scriptStatusHarness(t)
		m.replaceEngine(h.Engine)
		cell := spawnStatusCell(t, h, m.SessionID(), "Check transfer")
		if got := ui.StripANSI(m.View().Content); strings.Contains(got, "1 script") {
			t.Fatalf("View queried the live roster before Update: %q", got)
		}
		_, cmd := m.Update(ReloadResumeMsg{})
		assertScriptStatusLabel(t, m, "Check transfer")
		if _, duplicate := m.Update(ReloadResumeMsg{}); duplicate != nil {
			t.Fatal("a second start trigger scheduled another tick")
		}

		m.footerMessage, m.inspectorMode = "Status line is hidden", true
		_, cmd = m.Update(scriptStatusTick(t, cmd))
		if cmd == nil {
			t.Fatal("hidden footer prevented polling a running cell")
		}
		m.footerMessage, m.inspectorMode = "", false
		close(release)
		ctx := core.ContextWithSessionID(t.Context(), m.SessionID())
		if got, err := h.Engine.WaitCodeMode(ctx, cell, time.Minute, 0); err != nil || got.Status != "completed" {
			t.Fatalf("cell did not finish: %+v (%v)", got, err)
		}
		if got := ui.StripANSI(m.View().Content); !strings.Contains(got, "1 script · Check transfer") {
			t.Fatalf("View bypassed the snapshot after the cell finished: %q", got)
		}
		if _, poll := m.Update(scriptStatusTick(t, cmd)); poll != nil {
			t.Fatal("tick was rescheduled after the last cell finished")
		}
		assertScriptStatusLabel(t, m, "")
	})
}

func TestScriptStatusRapidSessionChangesInvalidateTicks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTestChatModel(false)
		m.width = 120
		h, _ := scriptStatusHarness(t)
		m.replaceEngine(h.Engine)
		a, b := m.sess, &session.Session{ID: "other-status-session"}
		spawnStatusCell(t, h, a.ID, "Only in A")
		spawnStatusCell(t, h, b.ID, "Only in B")
		// What Update does after a message that changed the session in place.
		change := func(sess *session.Session) tea.Cmd {
			previous := m.SessionID()
			m.sess = sess
			return m.syncScriptStatus(m, nil, previous, m.engine)
		}
		_, firstA := m.Update(scriptCellsStartMsg{})
		assertScriptStatusLabel(t, m, "Only in A")
		tickB := change(b)
		assertScriptStatusLabel(t, m, "Only in B")
		currentA := change(a)
		assertScriptStatusLabel(t, m, "Only in A")
		for _, stale := range []tea.Cmd{firstA, tickB} {
			if _, cmd := m.Update(scriptStatusTick(t, stale)); cmd != nil {
				t.Fatal("a stale tick scheduled another tick")
			}
		}
		if _, duplicate := m.Update(scriptCellsStartMsg{}); duplicate != nil {
			t.Fatal("stale ticks released the current guard")
		}
		if _, poll := m.Update(scriptStatusTick(t, currentA)); poll == nil {
			t.Fatal("the current tick was stranded by rapid switches")
		}
		assertScriptStatusLabel(t, m, "Only in A")
	})
}

func TestScriptStatusEngineReplacementInvalidatesSnapshot(t *testing.T) {
	m := newTestChatModel(false)
	m.width = 120
	h, _ := scriptStatusHarness(t)
	m.replaceEngine(h.Engine)
	spawnStatusCell(t, h, m.SessionID(), "Old engine only")
	_, old := m.Update(scriptCellsStartMsg{})
	assertScriptStatusLabel(t, m, "Old engine only")

	m.setTextareaValue("/model debug:fast")
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.engine == h.Engine {
		t.Fatal("mock model switch did not replace the engine")
	}
	m.clearFooterMessage()
	assertScriptStatusLabel(t, m, "")
	if _, cmd := m.Update(scriptStatusTick(t, old)); cmd != nil {
		t.Fatal("old engine tick scheduled another tick")
	}
}

func TestScriptStatusUsesReattachedRunEngineOnSwitch(t *testing.T) {
	m, next := newTestChatModel(false), newTestChatModel(false)
	m.width, m.height = 120, 32
	h, _ := scriptStatusHarness(t)
	cellID := spawnStatusCell(t, h, next.SessionID(), "Background transfer")
	manager := NewMainRunManager(t.Context())
	t.Cleanup(func() { manager.Close(time.Second) })
	must.NoErr(t, must.ErrOf(manager.Start(next.SessionID(), MainRunExecution{
		Engine: h.Engine,
		Execute: func(ctx context.Context, _ func(ui.StreamEvent)) error {
			<-ctx.Done()
			return ctx.Err()
		},
	})))
	next.SetMainRunManager(manager)
	visible, _ := m.Update(sessionSwitchedMsg{model: next})
	if visible != next || !next.streaming || next.engine == h.Engine {
		t.Fatal("expected the switch to reattach the original run with a new model engine")
	}
	assertScriptStatusLabel(t, next, "Background transfer")
	assertPendingChatScriptWait(t, next, cellID, "Background transfer")
}

func scriptStatusHarness(t *testing.T) (*testutil.EngineHarness, chan struct{}) {
	t.Helper()
	h := testutil.NewEngineHarness()
	t.Cleanup(h.Engine.CloseCodeMode)
	h.AddTool(codetool.NewExec())
	release := make(chan struct{})
	tool := h.AddMockTool("block_fixture", "")
	tool.Exposure.Allowed = true
	tool.ExecuteFn = func(ctx context.Context, _ json.RawMessage) (core.ToolOutput, error) {
		select {
		case <-release:
			return core.TextOutput("Released"), nil
		case <-ctx.Done():
			return core.ToolOutput{}, ctx.Err()
		}
	}
	return h, release
}

func spawnStatusCell(t *testing.T, h *testutil.EngineHarness, id, label string) string {
	t.Helper()
	h.Provider.AddToolCall("spawn", tools.CodeExecToolName, map[string]any{
		"code": "await tools.block_fixture({})", "label": label, "max_wait": 0,
	}).AddTextResponse("Started the script.")
	ctx := core.ContextWithSessionID(t.Context(), id)
	must.NoErr(t, must.ErrOf(h.Stream(ctx, core.Request{Messages: []core.Message{core.UserText("Start")}, Tools: h.Registry.AllSpecs()})))
	cells := h.Engine.CodeModeCells(id)
	if len(cells) != 1 || !cells[0].Live || cells[0].Label != label {
		t.Fatalf("expected a detached cell labelled %q, got %+v", label, cells)
	}
	return cells[0].CellID
}

func assertScriptStatusLabel(t *testing.T, m *Model, label string) {
	t.Helper()
	line := ui.StripANSI(m.renderStatusLine())
	if label == "" {
		if strings.Contains(line, " script") {
			t.Fatalf("unexpected live script in %q", line)
		}
	} else if !strings.Contains(line, "1 script · "+label) {
		t.Fatalf("missing current script %q in %q", label, line)
	}
}

func scriptStatusTick(t *testing.T, cmd tea.Cmd) scriptCellsTickMsg {
	t.Helper()
	if cmd == nil {
		t.Fatal("no script tick scheduled")
	}
	msg := cmd()
	tick, ok := msg.(scriptCellsTickMsg)
	if !ok {
		t.Fatalf("wanted a script tick, got %T", msg)
	}
	return tick
}
