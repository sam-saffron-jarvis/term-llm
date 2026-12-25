package ui

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/tools"
)

// maxTextBufferBytes is the maximum size of a subagent's text buffer.
// Once exceeded, new text is only added to previewLines, not the full buffer.
// This prevents unbounded memory growth from verbose subagents.
const (
	maxTextBufferBytes              = 64 * 1024 // 64KB
	maxSubagentPreviewLineBytes     = 4 * 1024  // Bounds newline-free verbose output retained for display.
	defaultSubagentTextPreviewLines = 4         // Independent of the nested tool-call preview limit.
)

// SubagentUsageCall preserves one child provider request for request-scoped pricing.
type SubagentUsageCall struct {
	Provider string
	Model    string
	Usage    core.Usage
	Guardian bool
}

// SubagentProgress tracks progress from a single spawned subagent.
type SubagentProgress struct {
	ToolCallID     string          // Links to parent's spawn_agent call
	AgentName      string          // e.g., "reviewer"
	Prompt         string          // Task/question passed to the subagent
	TextBuffer     strings.Builder // Text output (capped at maxTextBufferBytes)
	ActiveTools    []ToolSegment   // Currently running tools
	CompletedTools []ToolSegment   // Completed tools (for expanded view)
	Phase          string          // "Thinking", "Searching"
	StartTime      time.Time
	EndTime        time.Time
	Done           bool

	// Provider/model info used for accounting. Provider/Model remain the
	// display-only values and are blank when they match the parent.
	ResolvedProvider string
	ResolvedModel    string
	Provider         string
	Model            string

	// Stats retained after completion for /stats.
	ToolCalls         int
	InputTokens       int
	OutputTokens      int
	CachedInputTokens int
	CacheWriteTokens  int
	UsageCalls        []SubagentUsageCall
	ToolTime          time.Duration
	toolIntervalStart time.Time

	// For preview: last N lines of text
	previewLines    []string
	pendingGuardian map[string]tools.GuardianEvent // Guardian events received before nested tool start

	bufferTruncated bool // true if TextBuffer hit the cap and stopped growing
}

// ToolSegment represents a tool's execution state in a subagent.
type ToolSegment struct {
	CallID   string
	Name     string
	Info     string
	Args     json.RawMessage
	Guardian *tools.GuardianEvent
	Success  bool
	Done     bool
}

// SubagentTracker tracks progress from multiple concurrent subagents.
type SubagentTracker struct {
	mu           sync.RWMutex
	agents       map[string]*SubagentProgress // live agents by ToolCallID
	completed    map[string]*SubagentProgress // retained accounting after inline removal
	removed      map[string]struct{}          // tombstones for removed agents (prevents resurrection)
	previewLines int                          // preview mode line count (default 4)

	// Main agent's provider/model for comparison (only show subagent's if different)
	mainProvider string
	mainModel    string
}

// NewSubagentTracker creates a new tracker with default settings.
func NewSubagentTracker() *SubagentTracker {
	return &SubagentTracker{
		agents:       make(map[string]*SubagentProgress),
		completed:    make(map[string]*SubagentProgress),
		removed:      make(map[string]struct{}),
		previewLines: defaultSubagentTextPreviewLines,
	}
}

// SetMainProviderModel sets the main agent's provider and model for comparison.
// Subagent provider/model will only be displayed if different from main.
func (t *SubagentTracker) SetMainProviderModel(provider, model string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.mainProvider = provider
	t.mainModel = model
}

// GetOrCreate returns the progress tracker for a subagent, creating if needed.
// Returns nil if the subagent has already been removed (tombstone exists).
func (t *SubagentTracker) GetOrCreate(callID, agentName string) *SubagentProgress {
	t.mu.Lock()
	defer t.mu.Unlock()
	// Check tombstone first - don't resurrect removed agents
	if _, removed := t.removed[callID]; removed {
		return nil
	}
	if p, ok := t.agents[callID]; ok {
		return p
	}
	p := &SubagentProgress{
		ToolCallID:      callID,
		AgentName:       agentName,
		StartTime:       time.Now(),
		pendingGuardian: make(map[string]tools.GuardianEvent),
	}
	t.agents[callID] = p
	return p
}

// Get returns the progress tracker for a subagent, or nil if not found.
func (t *SubagentTracker) Get(callID string) *SubagentProgress {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.agents[callID]
}

// MarkDoneAt marks a subagent complete, freezes elapsed time, and closes any
// outstanding nested-tool interval.
func (t *SubagentTracker) MarkDoneAt(callID string, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if at.IsZero() {
		at = time.Now()
	}
	if p := t.agents[callID]; p != nil {
		if p.Done {
			return
		}
		p.Done = true
		p.EndTime = at
		p.closeToolInterval(at)
	}
}

// Remove removes a subagent from live tracking after spawn_agent completes.
// Its compact accounting snapshot remains available for session statistics.
func (t *SubagentTracker) Remove(callID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if p, exists := t.agents[callID]; exists {
		if p.EndTime.IsZero() {
			p.EndTime = time.Now()
			p.closeToolInterval(p.EndTime)
		}
		p.Done = true
		snapshot := *p
		snapshot.TextBuffer = strings.Builder{}
		snapshot.ActiveTools = nil
		snapshot.CompletedTools = nil
		snapshot.previewLines = nil
		snapshot.pendingGuardian = nil
		t.completed[callID] = &snapshot
		delete(t.agents, callID)
		t.removed[callID] = struct{}{} // tombstone prevents resurrection
	}
}

// Snapshots returns stable copies of all live and completed runs. Large prose
// buffers and previews are intentionally omitted; this API is for accounting.
func (t *SubagentTracker) Snapshots() []SubagentProgress {
	t.mu.RLock()
	defer t.mu.RUnlock()
	result := make([]SubagentProgress, 0, len(t.agents)+len(t.completed))
	appendSnapshot := func(p *SubagentProgress) {
		if p == nil {
			return
		}
		copy := *p
		copy.TextBuffer = strings.Builder{}
		copy.ActiveTools = nil
		copy.CompletedTools = nil
		copy.UsageCalls = append([]SubagentUsageCall(nil), p.UsageCalls...)
		copy.previewLines = nil
		copy.pendingGuardian = nil
		result = append(result, copy)
	}
	for _, p := range t.agents {
		appendSnapshot(p)
	}
	for _, p := range t.completed {
		appendSnapshot(p)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].StartTime.Equal(result[j].StartTime) {
			return result[i].ToolCallID < result[j].ToolCallID
		}
		return result[i].StartTime.Before(result[j].StartTime)
	})
	return result
}

// HandleTextDelta appends text to a subagent's buffer.
// The full buffer is capped at maxTextBufferBytes to prevent unbounded memory growth.
// Preview lines are always updated regardless of buffer cap.
func (t *SubagentTracker) HandleTextDelta(callID, text string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.agents[callID]
	if p == nil {
		return
	}
	// Only add to full buffer if under the cap
	if !p.bufferTruncated {
		if p.TextBuffer.Len()+len(text) <= maxTextBufferBytes {
			p.TextBuffer.WriteString(text)
		} else {
			// Write partial to fill up to cap, then stop
			remaining := maxTextBufferBytes - p.TextBuffer.Len()
			if remaining > 0 {
				p.TextBuffer.WriteString(text[:remaining])
			}
			p.bufferTruncated = true
		}
	}
	// Always update preview lines (these are bounded by maxLines)
	p.updatePreviewLines(text, defaultSubagentTextPreviewLines)
}

// HandleToolStartAt records a nested tool start and begins union tool timing.
func (t *SubagentTracker) HandleToolStartAt(callID, nestedCallID, toolName, toolInfo string, args json.RawMessage, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.agents[callID]
	if p == nil {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	if len(p.ActiveTools) == 0 {
		p.toolIntervalStart = at
	}
	tool := ToolSegment{
		CallID: nestedCallID,
		Name:   toolName,
		Info:   toolInfo,
		Args:   args,
	}
	if event, ok := p.pendingGuardian[nestedCallID]; ok {
		tool.Guardian = &event
		delete(p.pendingGuardian, nestedCallID)
	}
	p.ActiveTools = append(p.ActiveTools, tool)
	p.ToolCalls++
}

// HandleToolEndAt records a nested tool completion and closes union timing when idle.
func (t *SubagentTracker) HandleToolEndAt(callID, nestedCallID, toolName string, success bool, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.agents[callID]
	if p == nil {
		return
	}
	// Find and remove from active, add to completed
	for i, tool := range p.ActiveTools {
		if (nestedCallID != "" && tool.CallID == nestedCallID) || (nestedCallID == "" && tool.Name == toolName) {
			tool.Success = success
			tool.Done = true
			p.CompletedTools = append(p.CompletedTools, tool)
			p.ActiveTools = append(p.ActiveTools[:i], p.ActiveTools[i+1:]...)
			if len(p.ActiveTools) == 0 {
				p.closeToolInterval(at)
			}
			break
		}
	}
}

// HandleGuardianEvent attaches a guardian review to the exact nested tool.
func (t *SubagentTracker) HandleGuardianEvent(callID string, event tools.GuardianEvent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.agents[callID]
	if p == nil {
		if completed := t.completed[callID]; completed != nil {
			completed.addUsage(event.Model, "", event.Usage, true)
		}
		return
	}
	if !event.Usage.BillableCountersZero() {
		p.addUsage(event.Model, "", event.Usage, true)
	}
	if event.ToolCallID == "" {
		return
	}
	for i := range p.ActiveTools {
		if p.ActiveTools[i].CallID == event.ToolCallID {
			p.ActiveTools[i].Guardian = &event
			return
		}
	}
	for i := range p.CompletedTools {
		if p.CompletedTools[i].CallID == event.ToolCallID {
			p.CompletedTools[i].Guardian = &event
			return
		}
	}
	if p.pendingGuardian == nil {
		p.pendingGuardian = make(map[string]tools.GuardianEvent)
	}
	p.pendingGuardian[event.ToolCallID] = event
}

// HandlePhase updates the phase of a subagent.
func (t *SubagentTracker) HandlePhase(callID, phase string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.agents[callID]
	if p == nil {
		return
	}
	p.Phase = phase
}

// HandleInitAt captures the child start timestamp when provided.
func (t *SubagentTracker) HandleInitAt(callID, provider, model string, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.agents[callID]
	if p == nil {
		return
	}
	if !at.IsZero() {
		p.StartTime = at
	}
	p.ResolvedProvider, p.ResolvedModel = provider, model
	// Only store if different from main agent
	if provider != t.mainProvider || model != t.mainModel {
		p.Provider = provider
		p.Model = model
	}
}

// GetPreviewLines returns the current preview lines for external access.
func (p *SubagentProgress) GetPreviewLines() []string {
	return p.previewLines
}

// updatePreviewLines keeps the last N lines of text for preview.
func (p *SubagentProgress) updatePreviewLines(newText string, maxLines int) {
	// Add new lines
	for line := range strings.SplitSeq(newText, "\n") {
		if line != "" || len(p.previewLines) > 0 {
			p.previewLines = append(p.previewLines, boundSubagentPreviewLine(line))
		}
	}
	// Keep only last N lines
	if len(p.previewLines) > maxLines {
		p.previewLines = p.previewLines[len(p.previewLines)-maxLines:]
	}
}

func boundSubagentPreviewLine(line string) string {
	if len(line) <= maxSubagentPreviewLineBytes {
		return line
	}
	const prefix = "..."
	start := len(line) - (maxSubagentPreviewLineBytes - len(prefix))
	for start < len(line) && !utf8.RuneStart(line[start]) {
		start++
	}
	return prefix + line[start:]
}

// HandleUsageEvent retains full per-request usage, including cache counters.
func (t *SubagentTracker) HandleUsageEvent(callID string, event tools.SubagentEvent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.agents[callID]
	if p == nil {
		p = t.completed[callID]
	}
	if p == nil {
		return
	}
	p.addUsage(event.Model, event.Provider, event.Usage(), false)
}
func (p *SubagentProgress) addUsage(model, provider string, u core.Usage, guardian bool) {
	if u.BillableCountersZero() {
		return
	}
	if model == "" && !guardian {
		model = p.ResolvedModel
	}
	if provider == "" {
		provider = p.ResolvedProvider
	}
	p.UsageCalls = append(p.UsageCalls, SubagentUsageCall{Model: model, Provider: provider, Usage: u, Guardian: guardian})
	p.InputTokens += u.InputTokens
	p.OutputTokens += u.OutputTokens
	p.CachedInputTokens += u.CachedInputTokens
	p.CacheWriteTokens += u.CacheWriteTokens
}
func (p *SubagentProgress) closeToolInterval(at time.Time) {
	if at.IsZero() {
		at = time.Now()
	}
	if !p.toolIntervalStart.IsZero() {
		p.ToolTime += max(time.Duration(0), at.Sub(p.toolIntervalStart))
		p.toolIntervalStart = time.Time{}
	}
}

// Timing returns wall elapsed and union nested-tool time; parallel tools count once.
func (p SubagentProgress) Timing(now time.Time) (time.Duration, time.Duration) {
	end := p.EndTime
	if end.IsZero() {
		end = now
	}
	elapsed := max(time.Duration(0), end.Sub(p.StartTime))
	tools := p.ToolTime
	if !p.toolIntervalStart.IsZero() {
		tools += max(time.Duration(0), end.Sub(p.toolIntervalStart))
	}
	return elapsed, min(elapsed, tools)
}

// ResolvedModel reads one run's model without copying the retained accounting history.
func (t *SubagentTracker) ResolvedModel(callID string) string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if p := t.agents[callID]; p != nil {
		return p.ResolvedModel
	}
	if p := t.completed[callID]; p != nil {
		return p.ResolvedModel
	}
	return ""
}
