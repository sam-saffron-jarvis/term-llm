package subagentstatus

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/subagentview"
	"github.com/term-llm/term-llm/internal/tools"
	"github.com/term-llm/term-llm/internal/tools/agentrun"
)

type Source struct {
	Call   core.ToolCall
	Result core.ToolResult
	Parsed tools.SpawnAgentResult
}

func ResolveDurableStatus(ctx context.Context, store session.AgentRunStore, parent string, run subagentview.CompletedRun) subagentview.CompletedRun {
	if store == nil || !agentrun.Active(run.SubagentStatus) || run.AgentID == "" || parent == "" || run.AgentID == parent || run.Error != "" {
		return run
	}
	row, err := store.GetAgentRun(ctx, run.AgentID)
	if err != nil || row.ID != run.AgentID || row.ParentSessionID != parent || (!agentrun.Active(row.Status) && !agentrun.Terminal(row.Status)) {
		return run
	}
	return run.WithSubagentStatus(row.Status)
}

// ResolveTranscriptStatuses closes open spawn rows from later lifecycle receipts.
func ResolveTranscriptStatuses(messages []session.Message, sources []Source) {
	byCall := make(map[string]*Source)
	for i := range sources {
		s := &sources[i]
		if agentrun.Active(s.Parsed.Status) {
			byCall[s.Call.ID] = s
		}
	}
	if len(byCall) == 0 {
		return
	}
	open := make(map[string]*Source)
	for _, msg := range messages {
		for _, part := range msg.Parts {
			if part.Type != core.PartToolResult || part.ToolResult == nil {
				continue
			}
			observeReceipt(part.ToolResult, byCall, open)
		}
	}
}

func observeReceipt(r *core.ToolResult, byCall, open map[string]*Source) {
	if s := byCall[r.ID]; s != nil {
		id := strings.TrimSpace(cmp.Or(s.Parsed.AgentID, s.Parsed.SessionID))
		if id != "" {
			open[id] = s
		}
		return
	}
	for _, receipt := range lifecycleReceipts(r) {
		if s := open[receipt.AgentID]; s != nil && !receipt.StatusOnly && agentrun.Terminal(receipt.Status) {
			s.Parsed.Status = receipt.Status
			delete(open, receipt.AgentID)
		}
	}
}

type lifecycleReceipt struct {
	AgentID    string `json:"agent_id"`
	Status     string `json:"status"`
	StatusOnly bool   `json:"status_only"`
}

func lifecycleReceipts(r *core.ToolResult) []lifecycleReceipt {
	var rows []lifecycleReceipt
	switch r.Name {
	case tools.WaitAgentToolName, tools.ListAgentsToolName:
		if json.Unmarshal([]byte(r.Content), &rows) != nil {
			return nil
		}
	case tools.CancelAgentToolName, tools.ContinueAgentToolName:
		var row lifecycleReceipt
		if json.Unmarshal([]byte(r.Content), &row) == nil {
			rows = append(rows, row)
		}
	}
	return rows
}
