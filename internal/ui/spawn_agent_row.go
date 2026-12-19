package ui

import (
	"encoding/json"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/mattn/go-runewidth"
	"github.com/term-llm/term-llm/internal/formatutil"
	"github.com/term-llm/term-llm/internal/terminaltext"
	"github.com/term-llm/term-llm/internal/tools"
)

var spawnLabelStyle = lipgloss.NewStyle().Bold(true)

// minSpawnLabelWidth keeps a recognizable label on narrow terminals; the row
// wraps rather than reducing the assignment to an ellipsis.
const minSpawnLabelWidth = 12

// SpawnAgentLabel returns the plain-text assignment from spawn_agent
// arguments, or "" when the call carried no usable label.
func SpawnAgentLabel(args json.RawMessage) string {
	var a struct {
		Label string `json:"label"`
	}
	if len(args) == 0 || json.Unmarshal(args, &a) != nil {
		return ""
	}
	return terminaltext.SanitizeSingleLine(formatutil.NormalizeDisplayLabel(a.Label))
}

func spawnAgentLabel(seg *Segment) string {
	if seg.SubagentLabel != "" {
		return terminaltext.SanitizeSingleLine(formatutil.NormalizeDisplayLabel(seg.SubagentLabel))
	}
	return SpawnAgentLabel(seg.ToolArgs)
}

// renderSpawnAgentRow renders spawn rows that have progress or an assignment.
// A labelled row leads with the assignment; the template, progress and model
// follow muted. Child IDs and handles are never part of the row.
func renderSpawnAgentRow(seg *Segment, circle, info string, width, wavePos int, expanded bool) (string, bool) {
	if seg.ToolName != tools.SpawnAgentToolName {
		return "", false
	}
	label := spawnAgentLabel(seg)
	if !seg.SubagentHasProgress && label == "" {
		return "", false
	}
	meta := spawnAgentName(info)
	if seg.SubagentHasProgress {
		meta += "  " + formatSpawnAgentStats(seg.SubagentToolCalls, seg.SubagentTotalTokens, seg.SubagentStartTime, seg.SubagentEndTime)
		if pm := formatProviderModel(terminaltext.SanitizeSingleLine(seg.SubagentProvider), terminaltext.SanitizeSingleLine(seg.SubagentModel)); pm != "" {
			meta += "  " + pm
		}
	}
	if label == "" {
		// Unlabelled rows keep their established "@agent  stats" form.
		name, stats, _ := strings.Cut(meta, "  ")
		return appendToolExpandHint(circle+" "+name+"  "+paramStyle.Render(stats), seg, expanded), true
	}
	if width > 0 {
		label = runewidth.Truncate(label, max(minSpawnLabelWidth, width-4-runewidth.StringWidth(meta)), "…")
	}
	title := spawnLabelStyle.Render(label)
	if seg.ToolStatus == ToolPending && !seg.SubagentHasProgress {
		title = RenderWaveText(label, wavePos)
	}
	return appendToolExpandHint(circle+" "+title+"  "+paramStyle.Render(meta), seg, expanded), true
}

// spawnAgentName extracts "@name" from tool info such as "@name: prompt...".
func spawnAgentName(info string) string {
	if name := extractAgentName(info); name != "" {
		return "@" + name
	}
	return "@agent"
}

// agentTargetInfo names a lifecycle call's targets by the labels of spawn rows
// this tracker already shows, matching each reference by ID or handle. It
// returns "" unless every target is known and labelled, leaving the tool's
// count-only preview in place.
func (t *ToolTracker) agentTargetInfo(name string, args json.RawMessage) string {
	var a struct {
		AgentIDs []string `json:"agent_ids"`
		AgentID  string   `json:"agent_id"`
		Mode     string   `json:"mode"`
	}
	switch name {
	case tools.WaitAgentToolName, tools.ContinueAgentToolName, tools.CancelAgentToolName:
		if json.Unmarshal(args, &a) != nil {
			return ""
		}
	default:
		return ""
	}
	refs := a.AgentIDs
	if name != tools.WaitAgentToolName {
		refs = []string{a.AgentID}
	}
	labels := make([]string, 0, len(refs))
	for _, ref := range refs {
		label := t.spawnLabelFor(ref)
		if label == "" {
			return ""
		}
		labels = append(labels, label)
	}
	if len(labels) == 0 {
		return ""
	}
	info := strings.Join(labels, ", ")
	if name == tools.WaitAgentToolName && (a.Mode == "peek" || a.Mode == "watch") {
		info = a.Mode + ": " + info
	}
	return "(" + info + ")"
}

func (t *ToolTracker) spawnLabelFor(ref string) string {
	if ref == "" {
		return ""
	}
	for i := range t.Segments {
		s := &t.Segments[i]
		if s.ToolName == tools.SpawnAgentToolName && (s.SubagentID == ref || (s.SubagentHandle != "" && s.SubagentHandle == ref)) {
			if label, ok := t.agentLabels[s.SubagentID]; ok {
				return terminaltext.SanitizeSingleLine(formatutil.NormalizeDisplayLabel(label))
			}
			return spawnAgentLabel(s)
		}
	}
	return ""
}
