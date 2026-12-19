package ui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
)

const rowChildID = "20261219-164233-1a2b3c4df8ac9841"

func spawnRowTracker(label string) *ToolTracker {
	tr := NewToolTracker()
	args, _ := json.Marshal(map[string]string{"agent_name": "developer", "prompt": "secret instructions", "label": label})
	tr.HandleToolStart("spawn", "spawn_agent", "(@developer: secret instructions)", args)
	return tr
}

func TestSpawnAgentRowLeadsWithAssignment(t *testing.T) {
	tr := spawnRowTracker("Review\tcancellation \x1b[31mraces")
	seg := &tr.Segments[0]
	pending := ansi.Strip(RenderToolSegment(seg, 0, 100, false))
	if !strings.Contains(pending, "Review cancellation [31mraces  @developer") || strings.Contains(pending, "secret") {
		t.Fatalf("pending row = %q", pending)
	}
	tr.HandleToolEndWithResult("spawn", true, "", `{"agent_id":"`+rowChildID+`","handle":"ak7m4","status":"running"}`, nil)
	seg.SubagentHasProgress, seg.SubagentToolCalls, seg.SubagentTotalTokens = true, 3, 1200
	seg.SubagentProvider, seg.SubagentModel = "venice", "sol"
	row := RenderToolSegment(seg, -1, 100, false)
	plain := ansi.Strip(row)
	if !strings.HasPrefix(plain, ansi.Strip(WorkingCircle())+" Review cancellation [31mraces  @developer  3 calls · 1.2k tokens") ||
		!strings.Contains(plain, "venice:sol") {
		t.Fatalf("progress row = %q", plain)
	}
	if strings.Contains(row, "\x1b[31m") {
		t.Fatalf("label escape reached the terminal: %q", row)
	}
	for _, id := range []string{rowChildID, "ak7m4"} {
		if strings.Contains(plain, id) {
			t.Fatalf("row exposes %q: %q", id, plain)
		}
	}
}

func TestSpawnAgentRowFitsNarrowTerminals(t *testing.T) {
	tr := spawnRowTracker(strings.Repeat("assignment ", 6))
	seg := &tr.Segments[0]
	seg.SubagentHasProgress, seg.SubagentToolCalls, seg.ToolExpandHint = true, 1, false
	plain := ansi.Strip(RenderToolSegment(seg, -1, 60, false))
	if w := runewidth.StringWidth(plain); w > 60 {
		t.Fatalf("row width %d > 60: %q", w, plain)
	}
	if !strings.Contains(plain, "…  @developer  1 call") {
		t.Fatalf("label was not truncated before the metadata: %q", plain)
	}
	// Very narrow rows keep a recognizable label and wrap instead.
	if plain := ansi.Strip(RenderToolSegment(seg, -1, 20, false)); !strings.Contains(plain, "assignment") {
		t.Fatalf("narrow row = %q", plain)
	}
}

func TestSpawnAgentRowWithoutLabelKeepsTemplateForm(t *testing.T) {
	for _, label := range []string{"", "ping @jarvis"} {
		tr := spawnRowTracker(label)
		seg := &tr.Segments[0]
		seg.SubagentHasProgress, seg.SubagentToolCalls = true, 1
		if plain := ansi.Strip(RenderToolSegment(seg, -1, 80, false)); !strings.Contains(plain, " @developer  1 call · 0 tokens") || strings.Contains(plain, "jarvis") {
			t.Fatalf("label %q row = %q", label, plain)
		}
	}
}

func TestLifecycleRowsNameKnownTargetsByLabel(t *testing.T) {
	tr := spawnRowTracker("Review cancellation races")
	tr.HandleToolEndWithResult("spawn", true, "", `{"agent_id":"`+rowChildID+`","handle":"ak7m4","status":"running"}`, nil)
	other := spawnRowTracker("Test wake delivery")
	other.Segments[0].ToolCallID = "spawn2"
	tr.Segments = append(tr.Segments, other.Segments[0])
	ApplySpawnAgentReceipt(&tr.Segments[len(tr.Segments)-1], `{"agent_id":"child-b","handle":"ap9x2","status":"running"}`)

	for _, tc := range []struct{ name, args, want string }{
		{"wait_agent", `{"agent_ids":["ak7m4","child-b"],"mode":"watch"}`, "wait_agent(watch: Review cancellation races, Test wake delivery)"},
		{"continue_agent", `{"agent_id":"` + rowChildID + `","instructions":"go"}`, "continue_agent(Review cancellation races)"},
		{"cancel_agent", `{"agent_id":"ap9x2"}`, "cancel_agent(Test wake delivery)"},
		// An unknown target keeps the count-only preview rather than guessing.
		{"wait_agent", `{"agent_ids":["ak7m4","azzzz"]}`, "wait_agent(2 subagents)"},
	} {
		callID := "call-" + tc.args
		tr.HandleToolStart(callID, tc.name, "(2 subagents)", json.RawMessage(tc.args))
		seg := &tr.Segments[len(tr.Segments)-1]
		if tc.name != "wait_agent" {
			seg.ToolInfo = "(subagent)"
		}
		tr.HandleToolEndWithInfo(callID, true, seg.ToolInfo)
		got := ansi.Strip(RenderToolSegment(seg, -1, 120, false))
		if !strings.Contains(strings.ReplaceAll(got, " (", "("), tc.want) {
			t.Fatalf("%s row = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestLifecycleRowsUseEffectiveLabelAfterContinue(t *testing.T) {
	tr := spawnRowTracker("Old assignment")
	tr.HandleToolEndWithResult("spawn", true, "", `{"agent_id":"`+rowChildID+`","handle":"ak7m4","status":"running"}`, nil)
	tr.HandleToolStart("steer", "continue_agent", "(subagent)", json.RawMessage(`{"agent_id":"ak7m4","instructions":"go","label":"New assignment"}`))
	tr.HandleToolEndWithResult("steer", true, "", `{"agent_id":"`+rowChildID+`","status":"running","label":"New assignment"}`, nil)
	tr.HandleToolStart("wait", "wait_agent", "(1 subagent)", json.RawMessage(`{"agent_ids":["ak7m4"]}`))
	if got := ansi.Strip(RenderToolSegment(&tr.Segments[len(tr.Segments)-1], -1, 120, false)); !strings.Contains(got, "New assignment") {
		t.Fatalf("later row = %q", got)
	}
	// The spawn row keeps its creation-time assignment.
	if got := ansi.Strip(RenderToolSegment(&tr.Segments[0], -1, 120, false)); !strings.Contains(got, "Old assignment") {
		t.Fatalf("spawn row = %q", got)
	}
}
