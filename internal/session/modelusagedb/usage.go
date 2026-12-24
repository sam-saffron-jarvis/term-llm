package modelusagedb

import (
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// Kind classifies why a model was billed inside a session.
type Kind string

const (
	Main           Kind = "main"
	Guardian       Kind = "guardian"
	Compaction     Kind = "compaction"
	SideQuestion   Kind = "side_question"
	Handover       Kind = "handover"
	Subagent       Kind = "subagent"
	CacheKeepalive Kind = "cache_keepalive"
)

// UnknownModel labels rows recorded before the billing model was resolved.
// Attribution is still useful without it: the kind separates delegated and
// helper spend from the session's own turns.
const UnknownModel = "unknown"

// Usage is durable per-model, per-kind token attribution for one session.
//
// The counters on the sessions row (input_tokens and friends) are a single
// undifferentiated bucket: main-model turns, guardian reviews, compaction,
// side questions and delegated subagent work all accumulate into the same
// columns through UpdateMetrics. Recorded history therefore cannot say which
// model spent what, and a session's own model is invisible in any per-model
// breakdown. These rows carry the attribution that bucket loses.
type Usage struct {
	Model              string `json:"model"`
	Kind               Kind   `json:"kind"`
	InputTokens        int    `json:"input_tokens"`
	OutputTokens       int    `json:"output_tokens"`
	CachedInputTokens  int    `json:"cached_input_tokens"`
	CacheWriteTokens   int    `json:"cache_write_tokens"`
	CacheWrite1hTokens int    `json:"cache_write_1h_tokens,omitempty"` // Part of CacheWriteTokens
	WebSearchRequests  int    `json:"web_search_requests,omitempty"`   // Provider-run searches billed per search
	LLMTurns           int    `json:"llm_turns"`
	ToolCalls          int    `json:"tool_calls"`
	// LLMMS and ToolMS are the model and tool time this attribution spent.
	// Runtime timing dies with the runtime, so a resumed session can only report
	// how long its work took if the durable rows carry it.
	LLMMS  int64 `json:"llm_ms"`
	ToolMS int64 `json:"tool_ms"`
	// Billing is zero for work recorded before v86.
	Billing core.UsageBilling `json:"billing,omitzero"`
}

// Tokens returns the row's counters as billable usage.
func (u Usage) Tokens() core.Usage {
	return core.Usage{
		InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, CachedInputTokens: u.CachedInputTokens,
		CacheWriteTokens: u.CacheWriteTokens, CacheWrite1hTokens: u.CacheWrite1hTokens, WebSearchRequests: u.WebSearchRequests, Billing: u.Billing,
	}
}

// BillableCountersZero reports whether the entry carries no token counters.
// Turn and tool counts alone never create a row: they would attribute work to a
// model without any evidence of what it cost.
func (u Usage) BillableCountersZero() bool {
	return u.InputTokens == 0 && u.OutputTokens == 0 && u.CachedInputTokens == 0 && u.CacheWriteTokens == 0
}

// RecordsNoWork reports whether the entry is worth a row at all. Elapsed time is
// evidence in its own right: a turn that spent minutes on tool calls without
// reporting tokens still did work, and dropping it would both understate the
// session and strand that slice of the clock.
func (u Usage) RecordsNoWork() bool {
	return u.BillableCountersZero() && u.LLMMS <= 0 && u.ToolMS <= 0
}

// Normalized clamps negative counters and supplies the fallback model and kind.
func (u Usage) Normalized() Usage {
	u.Model = strings.TrimSpace(u.Model)
	if u.Model == "" {
		u.Model = UnknownModel
	}
	// Trim the kind as well as the model: an untrimmed kind matches no consumer
	// and would sit beside the canonical row, double counting the same spend.
	u.Kind = Kind(strings.TrimSpace(string(u.Kind)))
	if u.Kind == "" {
		u.Kind = Main
	}
	u.InputTokens = max(0, u.InputTokens)
	u.OutputTokens = max(0, u.OutputTokens)
	u.CachedInputTokens = max(0, u.CachedInputTokens)
	u.CacheWriteTokens = max(0, u.CacheWriteTokens)
	u.CacheWrite1hTokens = min(max(0, u.CacheWrite1hTokens), u.CacheWriteTokens)
	u.WebSearchRequests = max(0, u.WebSearchRequests)
	u.LLMTurns = max(0, u.LLMTurns)
	u.ToolCalls = max(0, u.ToolCalls)
	u.LLMMS = max(0, u.LLMMS)
	u.ToolMS = max(0, u.ToolMS)
	return u
}

// New attributes u to model, with the turns and tool calls behind it.
func New(model string, kind Kind, u core.Usage, llmTurns, toolCalls int) Usage {
	return Usage{
		Model: model, Kind: kind, InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
		CachedInputTokens: u.CachedInputTokens, CacheWriteTokens: u.CacheWriteTokens, CacheWrite1hTokens: u.CacheWrite1hTokens, WebSearchRequests: u.WebSearchRequests,
		LLMTurns: llmTurns, ToolCalls: toolCalls, Billing: u.Billing,
	}
}
