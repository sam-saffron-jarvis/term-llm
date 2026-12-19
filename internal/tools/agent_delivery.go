package tools

import (
	"context"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentdelivery"
	"github.com/term-llm/term-llm/internal/tools/agentnotice"
	"github.com/term-llm/term-llm/internal/tools/agentrun"
)

func deliveryHooks() agentdelivery.Hooks {
	return agentdelivery.Hooks{
		Terminal:    agentTerminal,
		OwnerGone:   agentRunOwnerGone,
		StoresMatch: agentdelivery.StoresMatch,
		LocalEntries: func() []agentdelivery.LocalEntry {
			var entries []agentdelivery.LocalEntry
			processAgentEntries.Range(func(_, value any) bool {
				e := value.(*agentEntry)
				e.manager.mu.Lock()
				record := e.snapshotLocked()
				entry := agentdelivery.LocalEntry{Record: record, Dirty: e.terminalUnsaved, Store: e.manager.store}
				manager, id, generation := e.manager, record.ID, record.RunGeneration
				entry.ClearDirty = func() {
					if !manager.flushLabel(e) {
						return // the row is saved but a changed label is not
					}
					manager.mu.Lock()
					if e.record.ID == id && e.record.RunGeneration == generation {
						e.terminalUnsaved = false
					}
					manager.mu.Unlock()
				}
				e.manager.mu.Unlock()
				entries = append(entries, entry)
				return true
			})
			return entries
		},
		MarkNotifiedLocal: func(record session.AgentRun, at time.Time) {
			value, ok := processAgentEntries.Load(record.ID)
			if !ok {
				return
			}
			e := value.(*agentEntry)
			e.manager.mu.Lock()
			if e.record.ParentSessionID == record.ParentSessionID && e.record.RunGeneration == record.RunGeneration {
				e.record.NotifiedAt = at
			}
			e.manager.mu.Unlock()
		},
		WatchResolver: watchResolver(),
	}
}

// PendingAgentBarrier returns unobserved terminal generations only when all
// direct children are terminal.
func PendingAgentBarrier(ctx context.Context, store session.AgentRunDeliveryStore, parent string) ([]session.AgentRun, error) {
	return agentdelivery.PendingBarrier(ctx, store, parent, deliveryHooks())
}

// PendingAgentEvents returns eager notify_when_done events for interactive hosts.
func PendingAgentEvents(ctx context.Context, store session.AgentRunDeliveryStore, parent string) ([]session.AgentRun, error) {
	return agentdelivery.PendingEvents(ctx, store, parent, deliveryHooks())
}

// AgentLifecycleMessage formats trusted lifecycle metadata; see agentnotice.
func AgentLifecycleMessage(events []session.AgentRun, allDone bool, watches ...session.AgentWatch) core.Message {
	return agentnotice.Message(events, allDone, watches...)
}

// AcknowledgeAgentEvents acknowledges only the offered generations after success.
func AcknowledgeAgentEvents(ctx context.Context, store session.AgentRunDeliveryStore, records []session.AgentRun) error {
	return agentdelivery.AcknowledgeEvents(ctx, store, records, deliveryHooks())
}

func agentRunOwnerGone(record session.AgentRun) bool {
	if record.OwnerInstanceID == agentrun.CurrentOwner() {
		_, live := processAgentEntries.Load(record.ID)
		return !live
	}
	return agentrun.OwnerTerminated(record.OwnerInstanceID)
}
