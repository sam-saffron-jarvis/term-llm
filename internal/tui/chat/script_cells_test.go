package chat

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	codetool "github.com/term-llm/term-llm/internal/codemode/tool"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/ui"
)

func TestLaterChatTurnPendingWaitResolvesScriptLabel(t *testing.T) {
	t.Run("history", func(t *testing.T) {
		m := newTestChatModel(true)
		call := &core.ToolCall{ID: "spawn", Name: "spawn_script", Arguments: json.RawMessage(`{"label":"Earlier transfer"}`)}
		result := &core.ToolResult{ID: call.ID, Name: call.Name, Content: `{"cell_id":"s3k9x","status":"yielded"}`}
		m.messages = []session.Message{
			{ID: 1, Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: call}}},
			{ID: 2, Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: result}}},
			{ID: 3, Role: core.RoleUser, Parts: []core.Part{{Type: core.PartText, Text: "Check the transfer again"}}},
		}
		m.resetTracker()
		assertPendingChatScriptWait(t, m, "s3k9x", "Earlier transfer")
	})

	t.Run("roster after the spawn left the loaded window", func(t *testing.T) {
		m := newTestChatModel(true)
		h := testutil.NewEngineHarness()
		t.Cleanup(h.Engine.CloseCodeMode)
		h.AddTool(codetool.NewExec())
		block := h.AddMockTool("block_fixture", "")
		block.Exposure.Allowed = true
		block.ExecuteFn = func(ctx context.Context, _ json.RawMessage) (core.ToolOutput, error) {
			<-ctx.Done()
			return core.ToolOutput{}, ctx.Err()
		}
		h.Provider.AddToolCall("spawn", "spawn_script", map[string]any{
			"code": "await tools.block_fixture({})", "label": "Only in the roster", "max_wait": 0,
		}).AddTextResponse("Started the transfer.")
		ctx := core.ContextWithSessionID(t.Context(), m.SessionID())
		must.NoErr(t, must.ErrOf(h.Stream(ctx, core.Request{Messages: []core.Message{core.UserText("Start transfer")}, Tools: h.Registry.AllSpecs()})))
		cells := h.Engine.CodeModeCells(m.SessionID())
		if len(cells) != 1 || !cells[0].Live || cells[0].Label != "Only in the roster" {
			t.Fatalf("expected a detached, labelled cell: %+v", cells)
		}
		m.replaceEngine(h.Engine)
		m.resetTracker()
		assertPendingChatScriptWait(t, m, cells[0].CellID, "Only in the roster")
	})
}

func assertPendingChatScriptWait(t *testing.T, m *Model, cellID, label string) {
	t.Helper()
	args, err := json.Marshal(map[string]string{"cell_id": cellID})
	must.NoErr(t, err)
	m.handleStreamToolStart(streamEventMsg{}, ui.ToolStartEvent("wait", "wait_script", "", args), &streamCommandBuffer{})
	seg := ui.FindSegmentByCallID(m.tracker, "wait")
	if seg == nil || seg.ToolStatus != ui.ToolPending {
		t.Fatal("wait is not tracked as pending")
	}
	if got := ui.StripANSI(ui.RenderToolSegment(seg, 2, 100, false)); !strings.Contains(got, "wait_script ("+label+") · "+cellID) {
		t.Fatalf("pending target label missing: %q", got)
	}
}
