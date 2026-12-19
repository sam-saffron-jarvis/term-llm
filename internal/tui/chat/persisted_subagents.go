package chat

import (
	"cmp"
	"context"
	"maps"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/subagentview"
	"github.com/term-llm/term-llm/internal/tools"
	"github.com/term-llm/term-llm/internal/tools/agentrun"
	"github.com/term-llm/term-llm/internal/tui/chat/subagentstatus"
)

type persistedSubagentSource = subagentstatus.Source

type persistedSubagentsLoadedMsg struct {
	sessionID  string
	generation uint64
	runs       map[string]subagentview.CompletedRun
}

func discoverPersistedSubagents(messages []session.Message) []persistedSubagentSource {
	calls := make(map[string]core.ToolCall)
	order := make([]string, 0)
	results := make(map[string]core.ToolResult)
	for _, message := range messages {
		for _, part := range message.Parts {
			switch part.Type {
			case core.PartToolCall:
				if part.ToolCall == nil || part.ToolCall.Name != tools.SpawnAgentToolName || strings.TrimSpace(part.ToolCall.ID) == "" {
					continue
				}
				if _, exists := calls[part.ToolCall.ID]; !exists {
					order = append(order, part.ToolCall.ID)
				}
				calls[part.ToolCall.ID] = *part.ToolCall
			case core.PartToolResult:
				if part.ToolResult == nil || strings.TrimSpace(part.ToolResult.ID) == "" {
					continue
				}
				results[part.ToolResult.ID] = *part.ToolResult
			}
		}
	}
	sources := make([]persistedSubagentSource, 0, len(order))
	for _, callID := range order {
		result, ok := results[callID]
		if !ok {
			continue
		}
		parsed, err := tools.ParseSpawnAgentResult(result.Content)
		if err != nil && result.Display != "" {
			parsed, err = tools.ParseSpawnAgentResult(result.Display)
		}
		if err != nil {
			continue
		}
		sources = append(sources, persistedSubagentSource{Call: calls[callID], Result: result, Parsed: parsed})
	}
	subagentstatus.ResolveTranscriptStatuses(messages, sources)
	return sources
}

func persistedSubagentMatchesSource(run subagentview.CompletedRun, result tools.SpawnAgentResult) bool {
	childID := strings.TrimSpace(result.SessionID)
	agentID := cmp.Or(strings.TrimSpace(result.AgentID), childID)
	if agentID != run.AgentID || result.Status != run.SubagentStatus || childID != run.ChildSessionID || result.Output != run.Output || result.Error != run.Error || result.Type != run.ErrorType || result.Duration != run.DurationMs {
		return false
	}
	return childID == "" || run.ChildAvailable
}

func (m *Model) loadPersistedSubagentsCmd() tea.Cmd {
	if m == nil || m.sess == nil {
		return nil
	}
	m.persistedSubagentGeneration++
	generation := m.persistedSubagentGeneration
	sessionID := m.sess.ID
	m.messagesMu.Lock()
	sources := discoverPersistedSubagents(append([]session.Message(nil), m.messages...))
	m.messagesMu.Unlock()
	store := m.store
	runStore := session.AsAgentRunStore(store)
	existing := maps.Clone(m.persistedSubagents)
	// Parent result parsing is local and cheap. Install fallback cards now so the
	// first frame after resume already shows durable output; the command below
	// upgrades them with validated child activity.
	fallback := make(map[string]subagentview.CompletedRun, len(sources))
	for i := range sources {
		source := &sources[i]
		if cached := existing[source.Call.ID]; preserveTerminalStatus(cached, cmp.Or(strings.TrimSpace(source.Parsed.AgentID), strings.TrimSpace(source.Parsed.SessionID)), source.Parsed.Status) {
			source.Parsed.Status = cached.SubagentStatus
		}
		if cached, ok := existing[source.Call.ID]; ok && persistedSubagentMatchesSource(cached, source.Parsed) {
			fallback[source.Call.ID] = cached
			continue
		}
		fallback[source.Call.ID] = subagentview.Build(&source.Call, &source.Result, source.Parsed, nil, nil)
	}
	// The hydration command owns fallback. Live/watch updates only touch the UI copy.
	m.persistedSubagents = maps.Clone(fallback)
	m.invalidateHistoryCache()
	rootCtx := m.rootContext()
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(rootCtx, 5*time.Second)
		defer cancel()
		runs := maps.Clone(fallback)
		for i := range sources {
			if ctx.Err() != nil {
				break
			}
			source := &sources[i]
			if cached, ok := existing[source.Call.ID]; ok && !agentrun.Active(source.Parsed.Status) && persistedSubagentMatchesSource(cached, source.Parsed) {
				runs[source.Call.ID] = cached
				continue
			}
			var child *session.Session
			var childMessages []session.Message
			childID := strings.TrimSpace(source.Parsed.SessionID)
			if store != nil && childID != "" && childID != sessionID {
				loadedChild, err := store.Get(ctx, childID)
				if err == nil && loadedChild != nil && loadedChild.ParentID == sessionID {
					child = loadedChild
					if loaded, _, loadErr := session.LoadScrollbackWithBoundary(ctx, store, loadedChild); loadErr == nil {
						childMessages = loaded
					}
				}
			}
			run := subagentview.Build(&source.Call, &source.Result, source.Parsed, child, childMessages)
			runs[source.Call.ID] = subagentstatus.ResolveDurableStatus(ctx, runStore, sessionID, run)
		}
		return persistedSubagentsLoadedMsg{sessionID: sessionID, generation: generation, runs: runs}
	}
}

func (m *Model) applyPersistedSubagents(msg persistedSubagentsLoadedMsg) {
	if m == nil || m.sess == nil || msg.sessionID != m.sess.ID || msg.generation != m.persistedSubagentGeneration {
		return
	}
	// A watcher may have closed the row while this hydration was in flight.
	for callID, run := range msg.runs {
		if cached := m.persistedSubagents[callID]; preserveTerminalStatus(cached, run.AgentID, run.SubagentStatus) {
			msg.runs[callID] = run.WithSubagentStatus(cached.SubagentStatus)
		}
	}
	m.persistedSubagents = msg.runs
	m.invalidateHistoryCache()
}

func preserveTerminalStatus(cached subagentview.CompletedRun, id, status string) bool {
	return id != "" && id == cached.AgentID && agentrun.Active(status) && agentrun.Terminal(cached.SubagentStatus)
}
