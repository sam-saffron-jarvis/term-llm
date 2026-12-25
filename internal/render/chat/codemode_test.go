package chat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/ui"
)

func TestMessageBlockScriptReceiptsMatchStreaming(t *testing.T) {
	for _, name := range []string{"spawn_script", "wait_script", "cancel_script"} {
		for _, expanded := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/collapsed", true: "/expanded"}[expanded], func(t *testing.T) {
				args := json.RawMessage(`{"code":"text('hello');","cell_id":"cell-1"}`)
				call := core.ToolCall{ID: "call-1", Name: name, Arguments: args}
				const envelope = `{"cell_id":"cell-1","label":"Check progress","status":"yielded","elapsed_ms":1500,"state_committed":false,"max_wait":0,"has_more_output":true}`
				result := core.ToolResult{ID: call.ID, Name: name, Content: envelope, ContentParts: []core.ToolContentPart{
					{Type: core.ToolContentPartText, Text: "observed output"},
					{Type: core.ToolContentPartText, Text: "\n" + envelope},
				}}
				messages := []session.Message{
					{ID: 1, Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &call}}},
					{ID: 2, Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &result}}},
				}
				renderer := NewMessageBlockRendererWithContext(100, nil, messages, 0, expanded)
				history := strings.TrimSpace(ui.StripANSI(renderer.Render(&messages[0]).Rendered))
				tracker := ui.NewToolTracker()
				tracker.SetExpandHintShown(true)
				tracker.HandleToolStart(call.ID, name, "generic description", args)
				tracker.HandleToolEndWithResult(call.ID, true, "generic description", envelope, result.ContentParts)
				seg := ui.FindSegmentByCallID(tracker, call.ID)
				live := strings.TrimSpace(ui.StripANSI(ui.RenderToolSegment(seg, -1, 100, expanded)))
				if history != live {
					t.Fatalf("history/live differ:\nhistory:\n%s\nlive:\n%s", history, live)
				}
				for _, want := range []string{name, "cell-1", "Check progress", "running at 2s"} {
					if !strings.Contains(history, want) {
						t.Errorf("missing %q in %q", want, history)
					}
				}
				if strings.Contains(history, "state_committed") {
					t.Fatal("machine-readable envelope leaked into normal chat")
				}
				if expanded {
					if !strings.Contains(history, "observed output") {
						t.Fatal("expanded history did not reveal output")
					}
					if name == "spawn_script" && !strings.Contains(history, "text('hello');") {
						t.Fatal("expanded history did not reveal JavaScript")
					}
				} else if strings.Contains(history, "observed output") || strings.Contains(history, "text('hello');") {
					t.Fatal("collapsed receipt revealed body")
				}
			})
		}
	}
}

func TestHistoryScriptWithoutReceiptIsNotWorking(t *testing.T) {
	for _, name := range []string{"spawn_script", "wait_script", "cancel_script"} {
		t.Run(name, func(t *testing.T) {
			call := historyScriptCall("unfinished", name, `{"code":"return 1","cell_id":"s3k9x"}`)
			messages := []session.Message{{ID: 1, Role: core.RoleAssistant, Parts: []core.Part{call}}}
			r := NewRenderer(100, 30)
			history := ui.StripANSI(r.Render(RenderState{Messages: messages, Mode: RenderModeAltScreen}))
			if !strings.Contains(history, "○ ▸ "+name) || !strings.Contains(history, " · no receipt") {
				t.Fatalf("historical row without a receipt looks active: %q", history)
			}
			tracker := ui.NewToolTracker()
			tracker.HandleToolStart(call.ToolCall.ID, name, "", call.ToolCall.Arguments)
			pending := ui.RenderToolSegment(ui.FindSegmentByCallID(tracker, call.ToolCall.ID), 1, 100, false)
			if !strings.HasPrefix(pending, ui.WorkingCircle()) || strings.Contains(pending, "no receipt") {
				t.Fatalf("live tracker lost its pending indicator: %q", pending)
			}
		})
	}
}

func TestRenderEventScriptReceiptReachesStreamingBlock(t *testing.T) {
	const envelope = `{"cell_id":"cell-1","status":"completed","state_committed":true,"max_wait":0}`
	parts := []core.ToolContentPart{{Type: core.ToolContentPartText, Text: "render event output"}, {Type: core.ToolContentPartText, Text: "\n" + envelope}}
	renderer := NewRenderer(100, 30)
	renderer.SetToolsExpanded(true)
	renderer.HandleEvent(RenderEvent{Type: RenderEventStreamStart})
	renderer.HandleEvent(RenderEvent{Type: RenderEventStreamToolStart, ToolCallID: "call-1", ToolName: "spawn_script", ToolArgs: json.RawMessage(`{"code":"text(42);"}`)})
	renderer.HandleEvent(RenderEvent{Type: RenderEventStreamToolEnd, ToolCallID: "call-1", ToolName: "spawn_script", ToolSuccess: true, ToolOutput: envelope, ToolContentParts: parts})
	got := ui.StripANSI(renderer.streaming.Render(-1, false, false))
	for _, want := range []string{"text(42);", "render event output", "completed", "cell-1"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
}

func TestHistoryScriptLabelsFollowLoadedWindow(t *testing.T) {
	const label = "Check transfer"
	spawn := historyScriptCall("spawn", "spawn_script", `{"label":"Check transfer","code":"return 1"}`)
	wait := historyScriptCall("wait", "wait_script", `{"cell_id":"s3k9x"}`)
	for _, pending := range []bool{false, true} {
		name := "unknown"
		if pending {
			name = "pending"
		}
		t.Run(name, func(t *testing.T) {
			messages := []session.Message{
				{ID: 1, Role: core.RoleAssistant, Parts: []core.Part{spawn}},
				{ID: 2, Role: core.RoleTool, Parts: []core.Part{historyScriptResult("spawn", "spawn_script", `{"cell_id":"s3k9x","status":"yielded"}`)}},
				{ID: 3, Role: core.RoleUser, Parts: []core.Part{{Type: core.PartText, Text: "Check again"}}},
				{ID: 4, Role: core.RoleAssistant, Parts: []core.Part{wait}},
			}
			if !pending {
				messages = append(messages, session.Message{ID: 5, Role: core.RoleTool, Parts: []core.Part{
					historyScriptResult("wait", "wait_script", `{"cell_id":"s3k9x","status":"unknown"}`),
				}})
			}
			r := NewRenderer(100, 30)
			for _, tt := range []struct {
				window []session.Message
				want   string
			}{
				{messages[3:], "wait_script · s3k9x"},
				{messages, "wait_script (" + label + ") · s3k9x"},
				{messages[3:], "wait_script · s3k9x"},
			} {
				got := ui.StripANSI(r.renderHistory(RenderState{Messages: tt.window, Mode: RenderModeAltScreen}))
				if !strings.Contains(got, tt.want) {
					t.Fatalf("%d messages: expected %q in %q", len(tt.window), tt.want, got)
				}
			}
		})
	}
}

func TestHistoryScriptLabelsUseInvocationOrderWithinMessage(t *testing.T) {
	messages := []session.Message{
		{ID: 1, Role: core.RoleAssistant, Parts: []core.Part{
			historyScriptCall("early", "wait_script", `{"cell_id":"s3k9x"}`),
			historyScriptCall("spawn", "spawn_script", `{"label":"Earlier evidence for later wait"}`),
			historyScriptCall("later", "wait_script", `{"cell_id":"s3k9x"}`),
		}},
		{ID: 2, Role: core.RoleTool, Parts: []core.Part{
			historyScriptResult("early", "wait_script", `{"cell_id":"s3k9x","status":"unknown"}`),
			historyScriptResult("spawn", "spawn_script", `{"cell_id":"s3k9x","status":"yielded"}`),
			historyScriptResult("later", "wait_script", `{"cell_id":"s3k9x","status":"unknown"}`),
		}},
	}
	r := NewRenderer(100, 30)
	got := ui.StripANSI(r.renderHistory(RenderState{Messages: messages, Mode: RenderModeAltScreen}))
	before, after, hasSpawn := strings.Cut(got, "  spawn_script · s3k9x")
	if !hasSpawn || !strings.Contains(before, "wait_script · s3k9x · unknown") || !strings.Contains(after, "wait_script (Earlier evidence for later wait) · s3k9x · unknown") {
		t.Fatalf("row order or label evidence lost: %q", got)
	}
}

func TestHistoryScriptBlockCacheTracksChangedReceipt(t *testing.T) {
	wait := historyScriptCall("wait", "wait_script", `{"cell_id":"s3k9x"}`)
	result := historyScriptResult("wait", "wait_script", `{"cell_id":"s3k9x","status":"running","elapsed_ms":5000}`)
	result.ToolResult.ContentParts = []core.ToolContentPart{{Type: core.ToolContentPartText, Text: "first part"}}
	messages := []session.Message{
		{ID: 1, Role: core.RoleAssistant, Parts: []core.Part{wait}},
		{ID: 2, Role: core.RoleTool, Parts: []core.Part{result}},
	}
	r := NewRenderer(100, 30)
	r.SetToolsExpanded(true)
	state := RenderState{Messages: messages, Mode: RenderModeAltScreen}
	first := ui.StripANSI(r.renderHistory(state))
	if !strings.Contains(first, "running at 5s") || !strings.Contains(first, "first part") {
		t.Fatalf("missing initial observation: %q", first)
	}
	// Same message IDs, text, argument hashes and resolved title; both the raw
	// receipt and separately stored output parts can change independently.
	result.ToolResult.Content = `{"cell_id":"s3k9x","status":"expired","elapsed_ms":5000}`
	changed := ui.StripANSI(r.renderHistory(state))
	if !strings.Contains(changed, "expired · 5s") || strings.Contains(changed, "running at") {
		t.Fatalf("stale receipt in cached block: %q", changed)
	}
	result.ToolResult.ContentParts[0].Text = "other part"
	changed = ui.StripANSI(r.renderHistory(state))
	if !strings.Contains(changed, "other part") || strings.Contains(changed, "first part") {
		t.Fatalf("stale output in cached block: %q", changed)
	}
}

func TestCachedHistorySignatureOnlyTracksMatchedScriptResults(t *testing.T) {
	const padding = `"padding":"`
	long := strings.Repeat("x", 128)
	receipt := `{"cell_id":"s3k9x","status":"running",` + padding + long + `","elapsed_ms":5000,"tail":"` + long + `"}`
	call := historyScriptCall("wait", "wait_script", `{"cell_id":"s3k9x"}`)
	result := historyScriptResult("wait", "", receipt)
	unrelated := historyScriptResult("unmatched", "", "arbitrary tool output")
	messages := []session.Message{
		{ID: 1, Role: core.RoleAssistant, Parts: []core.Part{call}},
		{ID: 2, Role: core.RoleTool, Parts: []core.Part{result, unrelated}},
	}
	r := NewRenderer(100, 30)
	before := r.CachedHistorySignature(messages)
	unrelated.ToolResult.Content = "different ordinary output"
	if got := r.CachedHistorySignature(messages); got != before {
		t.Fatal("an unrelated unnamed result invalidated the script history")
	}
	result.ToolResult.Content = strings.Replace(receipt, "5000", "6000", 1)
	if got := r.CachedHistorySignature(messages); got == before {
		t.Fatal("missed matched unnamed receipt with a same-length, same-status change")
	}
}

func TestHistoryScriptUnlabelledSpawnReplacesEarlierEvidence(t *testing.T) {
	messages := []session.Message{
		{ID: 1, Role: core.RoleAssistant, Parts: []core.Part{historyScriptCall("spawn", "spawn_script", `{"label":"Original label"}`)}},
		{ID: 2, Role: core.RoleTool, Parts: []core.Part{historyScriptResult("spawn", "", `{"cell_id":"s3k9x","status":"yielded"}`)}},
		{ID: 3, Role: core.RoleAssistant, Parts: []core.Part{historyScriptCall("before", "wait_script", `{"cell_id":"s3k9x"}`)}},
		{ID: 4, Role: core.RoleAssistant, Parts: []core.Part{historyScriptCall("spawn", "spawn_script", `{"code":"return 1"}`)}},
		{ID: 5, Role: core.RoleTool, Parts: []core.Part{historyScriptResult("spawn", "", `{"cell_id":"s3k9x","status":"completed"}`)}},
		{ID: 6, Role: core.RoleAssistant, Parts: []core.Part{historyScriptCall("after", "wait_script", `{"cell_id":"s3k9x"}`)}},
	}
	r := NewRenderer(100, 30)
	got := ui.StripANSI(r.Render(RenderState{Messages: messages, Mode: RenderModeAltScreen}))
	before, after, ok := strings.Cut(got, "spawn_script · s3k9x · return 1")
	if !ok || !strings.Contains(before, "wait_script (Original label) · s3k9x") || !strings.Contains(after, "wait_script · s3k9x · no receipt") {
		t.Fatalf("the later unlabelled spawn leaked its predecessor's label: %q", got)
	}
	labels := r.ScriptLabels(messages)
	if label, ok := labels["s3k9x"]; !ok || label != "" {
		t.Fatalf("tracker seed must retain the unlabelled spawn: %v", labels)
	}
}

func historyScriptCall(id, name, args string) core.Part {
	return core.Part{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: id, Name: name, Arguments: json.RawMessage(args)}}
}

func historyScriptResult(id, name, content string) core.Part {
	return core.Part{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: id, Name: name, Content: content}}
}
