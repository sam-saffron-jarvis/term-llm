package core

import "strings"

// TurnMetrics contains metrics collected during a turn.
type TurnMetrics struct {
	InputTokens        int          // Non-cached, non-cache-write input tokens this turn
	OutputTokens       int          // Tokens generated as output this turn
	CachedInputTokens  int          // Input tokens served from cache (cache read) this turn
	CacheWriteTokens   int          // Input tokens written to cache (cache creation) this turn
	CacheWrite1hTokens int          // Part of CacheWriteTokens written to a one-hour cache
	WebSearchRequests  int          // Provider-run searches billed per search this turn
	ToolCalls          int          // Number of tools executed this turn
	Billing            UsageBilling `json:",omitzero"` // Who billed this turn, and how
}

// AddUsage accumulates one provider request's billable counters.
func (m *TurnMetrics) AddUsage(u Usage) {
	total := m.Usage()
	total.addBilling(u)
	m.Billing = total.Billing
	m.InputTokens += u.InputTokens
	m.OutputTokens += u.OutputTokens
	m.CachedInputTokens += u.CachedInputTokens
	m.CacheWriteTokens += u.CacheWriteTokens
	m.CacheWrite1hTokens += u.CacheWrite1hTokens
	m.WebSearchRequests += u.WebSearchRequests
}

// Usage returns the turn's billable counters.
func (m TurnMetrics) Usage() Usage {
	return Usage{
		InputTokens: m.InputTokens, OutputTokens: m.OutputTokens, CachedInputTokens: m.CachedInputTokens,
		CacheWriteTokens: m.CacheWriteTokens, CacheWrite1hTokens: m.CacheWrite1hTokens, WebSearchRequests: m.WebSearchRequests,
		Billing: m.Billing,
	}
}

type SteeringStatus string

const (
	SteeringQueued    SteeringStatus = "queued"
	SteeringCommitted SteeringStatus = "committed"
)

// Continuation is an engine execution boundary, not a new user request. Messages
// contain completed history; Pending contains only calls not yet dispatched.
// Tool results in Messages are never fed back through the tool executor.
type Continuation struct {
	// Private restart state only. Never deserialize execution grants from a tool call.
	VideoReader         string                `json:",omitempty"`
	PendingVideoUploads map[string]string     `json:",omitempty"`
	PendingRecallTools  []string              `json:",omitempty"` // Names actually offered before suspension; not a scope grant.
	StallGuard          *StallGuardCheckpoint `json:",omitempty"`
	PendingMetrics      TurnMetrics
	BaseMessageCount    int
	DiscardPartial      bool
	Request             Request
	Turn                int
	Pending             []ToolCall
	ProviderState       []byte
	Interrupted         bool
}

// StallGuardCheckpoint retains run evidence when compaction has removed the
// original prompt, outcomes or notices from the active continuation history.
type StallGuardCheckpoint struct {
	// Older checkpoints stored the entire expanded message as UserRequest.
	// Do not restore that field as classifier evidence on upgrade.
	UserRequest         string `json:"PromptExcerpt"`
	ToolsSinceUser      int
	ToolsThisRun        int
	LastToolName        string
	LastToolError       bool
	NudgesUsed          int
	NudgedSinceLastTool bool
}

// CommittedText is the completed assistant prefix of this invocation, excluding
// history from earlier user turns and any discarded partial provider attempt.
func (c *Continuation) CommittedText() string {
	if c == nil {
		return ""
	}
	var text strings.Builder
	for _, message := range c.Request.Messages[min(max(c.BaseMessageCount, 0), len(c.Request.Messages)):] {
		if message.Role == RoleAssistant {
			text.WriteString(MessageText(message))
		}
	}
	return text.String()
}
