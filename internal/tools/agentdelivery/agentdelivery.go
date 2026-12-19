package agentdelivery

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentwake"
)

// LocalEntry is one in-process agent record included even if persistence failed.
type LocalEntry struct {
	Record     session.AgentRun
	Dirty      bool
	Store      session.AgentRunStore
	ClearDirty func()
}

// Hooks supplies tools-package process state to delivery reconciliation.
type Hooks struct {
	Terminal          func(string) bool
	OwnerGone         func(session.AgentRun) bool
	StoresMatch       func(local session.AgentRunStore, store session.AgentRunDeliveryStore) bool
	LocalEntries      func() []LocalEntry
	MarkNotifiedLocal func(session.AgentRun, time.Time)
	WatchResolver     agentwake.Resolver
}

func eventPending(record session.AgentRun) bool {
	return record.CollectedAt.IsZero() && record.NotifiedAt.IsZero() && !record.WakeSuppressed && record.StopReason != "parent_stopped"
}

func eagerOrigin(origin string) bool { return origin == "web" || origin == "tui" }

// PendingBarrier returns unobserved terminal generations only when all direct
// children are terminal. Neither origin nor notify_when_done affects membership.
func PendingBarrier(ctx context.Context, store session.AgentRunDeliveryStore, parent string, h Hooks) ([]session.AgentRun, error) {
	if parent == "" {
		return nil, nil
	}
	var rows []session.AgentRun
	persisted := make(map[string]bool)
	if store != nil {
		var err error
		rows, err = store.ListAgentRuns(ctx, parent)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			persisted[row.ID] = true
		}
	}
	var localErr error
	var local []session.AgentRun
	outstanding := false
	if h.LocalEntries != nil {
		for _, entry := range h.LocalEntries() {
			record := entry.Record
			if record.ParentSessionID != parent || (store != nil && !persisted[record.ID] && (h.StoresMatch == nil || !h.StoresMatch(entry.Store, store))) {
				continue
			}
			local = append(local, record)
			if !h.Terminal(record.Status) {
				outstanding = true
			} else if entry.Dirty && store != nil {
				if err := store.PutAgentRun(ctx, record); err != nil {
					localErr = fmt.Errorf("persist terminal agent %s: %w", record.ID, err)
				} else if entry.ClearDirty != nil {
					entry.ClearDirty()
				}
			}
		}
	}
	if localErr != nil {
		return nil, localErr
	}
	if outstanding {
		return nil, nil
	}
	rows = local
	if store != nil {
		var err error
		rows, err = store.ListAgentRuns(ctx, parent)
		if err != nil {
			return nil, err
		}
		seen := make(map[string]bool, len(rows))
		for _, row := range rows {
			seen[row.ID] = true
		}
		for _, row := range local {
			if !seen[row.ID] {
				if err := store.PutAgentRun(ctx, row); err != nil {
					return nil, fmt.Errorf("persist local agent %s: %w", row.ID, err)
				}
				rows = append(rows, row)
			}
		}
	}
	var pending []session.AgentRun
	for _, record := range rows {
		if record.ParentSessionID != parent {
			continue
		}
		if !h.Terminal(record.Status) {
			if !h.OwnerGone(record) {
				return nil, nil
			}
			record.Status = "interrupted"
			if record.StopReason != "parent_stopped" {
				record.StopReason = "host_restarted"
			}
			if !eventPending(record) {
				if err := store.PutAgentRun(ctx, record); err != nil {
					return nil, fmt.Errorf("recover observed agent %s: %w", record.ID, err)
				}
			}
		}
		if eventPending(record) {
			pending = append(pending, record)
		}
	}
	return pending, nil
}

// PendingEvents returns eager notify_when_done events for interactive hosts.
func PendingEvents(ctx context.Context, store session.AgentRunDeliveryStore, parent string, h Hooks) ([]session.AgentRun, error) {
	if store == nil || parent == "" {
		return nil, nil
	}
	rows, err := store.ListPendingAgentRunsForParent(ctx, parent)
	if err != nil {
		return nil, err
	}
	var pending []session.AgentRun
	for _, record := range rows {
		if record.ParentSessionID != parent || !eagerOrigin(record.NotifyOrigin) || !eventPending(record) {
			continue
		}
		if !h.Terminal(record.Status) {
			if !h.OwnerGone(record) {
				continue
			}
			record.Status, record.StopReason = "interrupted", "host_restarted"
		}
		if record.NotifyWhenDone || record.StopReason == "host_restarted" {
			pending = append(pending, record)
		}
	}
	return pending, nil
}

// PendingWake is the single coalescing policy for list/deliver hosts.
func PendingWake(ctx context.Context, store session.AgentRunDeliveryStore, parent string, h Hooks) (agentwake.PendingAgentWakeResult, error) {
	var result agentwake.PendingAgentWakeResult
	if parent == "" {
		return result, nil
	}
	eager, err := PendingEvents(ctx, store, parent, h)
	if err != nil {
		return result, err
	}
	barrier, err := PendingBarrier(ctx, store, parent, h)
	if err != nil {
		return result, err
	}
	var runStore session.AgentRunStore
	if store != nil {
		runStore = store
	}
	watches, err := agentwake.PendingWatches(ctx, runStore, parent, h.WatchResolver)
	if err != nil {
		return result, err
	}
	if len(barrier) > 0 {
		result.Barrier = true
		result.Events = agentwake.DedupeEvents(barrier, eager)
	} else {
		result.Events = agentwake.DedupeEvents(eager)
	}
	for _, match := range watches {
		result.Events = agentwake.DedupeEvents(result.Events, match.Events)
	}
	if len(result.Events) > 0 {
		result.Watches = watches
	}
	return result, nil
}

// AcknowledgeEvents acknowledges only the offered generations after success.
func AcknowledgeEvents(ctx context.Context, store session.AgentRunDeliveryStore, records []session.AgentRun, h Hooks) error {
	for _, record := range records {
		at := time.Now()
		if store != nil {
			if _, err := store.MarkAgentRunNotified(ctx, record.ID, record.RunGeneration, at); err != nil {
				return err
			}
		}
		if h.MarkNotifiedLocal != nil {
			h.MarkNotifiedLocal(record, at)
		}
	}
	return nil
}

// AcknowledgeWake acknowledges offered generations and satisfied watches.
func AcknowledgeWake(ctx context.Context, store session.AgentRunDeliveryStore, parent string, events []session.AgentRun, watches []session.AgentWatchClaim, h Hooks) error {
	if err := AcknowledgeEvents(ctx, store, events, h); err != nil {
		return err
	}
	var runStore session.AgentRunStore
	if store != nil {
		runStore = store
	}
	return agentwake.AcknowledgeWatchesForParent(ctx, runStore, parent, watches)
}

// WakeNeedsAcknowledgment reports whether a retry could still acknowledge work.
func WakeNeedsAcknowledgment(ctx context.Context, store session.AgentRunDeliveryStore, parent string, events []session.AgentRun, watches []session.AgentWatchClaim) bool {
	for _, event := range events {
		if store == nil {
			return true
		}
		row, err := store.GetAgentRun(ctx, event.ID)
		if err != nil {
			return true
		}
		if row.RunGeneration == event.RunGeneration && row.NotifiedAt.IsZero() && row.CollectedAt.IsZero() && !row.WakeSuppressed && row.StopReason != "parent_stopped" {
			return true
		}
	}
	var runStore session.AgentRunStore
	if store != nil {
		runStore = store
	}
	return agentwake.WatchesNeedAcknowledgment(ctx, runStore, parent, watches)
}

// Ensure core remains linked for callers using media-bearing local records.
var _ = core.MediaArtifact{}

// StoresMatch reports whether a local agent store and delivery store identify
// the same durable session store.
func StoresMatch(local session.AgentRunStore, store session.AgentRunDeliveryStore) bool {
	if local == nil || store == nil {
		return false
	}
	if left, ok := local.(session.Store); ok {
		if right, ok := store.(session.Store); ok {
			a, errA := session.SessionInputStoreIdentity(left)
			b, errB := session.SessionInputStoreIdentity(right)
			if errA == nil && errB == nil && a == b {
				return true
			}
		}
	}
	return reflect.TypeOf(local).Comparable() && local == session.AgentRunStore(store)
}
