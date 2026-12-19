package agentwake

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentctx"
	"github.com/term-llm/term-llm/internal/tools/agentrun"
)

// Register validates and stores one durable await_agents watch. A non-empty
// error string is a tool-facing validation failure.
func Register(ctx context.Context, parent string, agentIDs []string, mode string, failFast bool, note string, store session.AgentRunStore, resolver Resolver, getTarget func(context.Context, string, string) (session.AgentRun, error)) (map[string]any, string) {
	if len(agentIDs) == 0 {
		return nil, "agent_ids is required and must not be empty"
	}
	ids := make([]string, 0, len(agentIDs))
	seen := make(map[string]bool, len(agentIDs))
	for _, raw := range agentIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, "agent_ids must contain non-empty IDs"
		}
		if seen[id] {
			return nil, fmt.Sprintf("agent_ids contains duplicate %q", id)
		}
		seen[id] = true
		ids = append(ids, id)
	}
	mode = strings.TrimSpace(mode)
	if mode == "" {
		mode = session.AgentWatchModeAll
	}
	if mode != session.AgentWatchModeAll && mode != session.AgentWatchModeAny {
		return nil, "mode must be all or any"
	}
	if utf8.RuneCountInString(note) > MaxAwaitAgentsNoteRunes {
		return nil, fmt.Sprintf("note must be at most %d characters", MaxAwaitAgentsNoteRunes)
	}
	if agentctx.LifecycleRestricted(ctx) {
		return nil, "This host lifecycle turn cannot register child waits."
	}
	watchStore := session.AgentWatchStoreFrom(store)
	if watchStore == nil {
		return nil, "await_agents requires durable session watch storage; use wait_agent on this host"
	}
	if !HostSupported(ctx, agentctx.CompletionWake(ctx) != nil) {
		return nil, "await_agents is unavailable on this host because it has no automatic parent wake; use wait_agent"
	}
	if parentStore, ok := store.(interface {
		Get(context.Context, string) (*session.Session, error)
	}); ok {
		sess, err := parentStore.Get(ctx, parent)
		if errors.Is(err, session.ErrNotFound) || errors.Is(err, sql.ErrNoRows) || (err == nil && (sess == nil || sess.Archived)) {
			return nil, "await_agents requires an active, unarchived parent session"
		}
		if err != nil {
			return nil, err.Error()
		}
	}
	targets := make([]session.AgentWatchTarget, 0, len(ids))
	for i, id := range ids {
		record, err := getTarget(ctx, id, parent)
		if err != nil {
			return nil, fmt.Sprintf("%s: %v", id, err)
		}
		targets = append(targets, session.AgentWatchTarget{ChildSessionID: id, RunGeneration: record.RunGeneration, Position: i})
	}
	now := time.Now()
	watch := session.AgentWatch{
		ID: session.NewID(), ParentSessionID: parent, Mode: mode, FailFast: failFast,
		Note: note, State: session.AgentWatchStatePending, OwnerInstanceID: agentrun.CurrentOwner(), CreatedAt: now, UpdatedAt: now, Targets: targets,
	}
	if origin, ok := agentctx.QueueAgentOriginFromContext(ctx); ok && origin.SessionID == parent {
		watch.ParentResponseID = origin.ResponseID
	}
	if err := watchStore.CreateAgentWatch(ctx, watch); err != nil {
		return nil, fmt.Sprintf("register await_agents watch: %v", err)
	}
	status := "pending"
	if matches, err := PendingWatches(ctx, store, parent, resolver); err == nil {
		for _, match := range matches {
			if match.Watch.ID == watch.ID {
				status = "ready"
				if wake := agentctx.CompletionWake(ctx); wake != nil {
					wake(parent)
				}
				break
			}
		}
	}
	if status == "pending" {
		if watches, err := watchStore.ListAgentWatches(ctx, parent); err == nil {
			found := false
			for _, row := range watches {
				if row.ID == watch.ID && row.State == session.AgentWatchStatePending && !row.WakeSuppressed {
					found = true
					break
				}
			}
			if !found {
				status = "settled"
			}
		}
	}
	receiptTargets := make([]map[string]any, 0, len(targets))
	for _, target := range targets {
		receiptTargets = append(receiptTargets, map[string]any{"agent_id": target.ChildSessionID, "run_generation": target.RunGeneration})
	}
	next := AgentAwaitDefaultNext
	if status == "settled" {
		next = AgentAwaitSettledNext
	}
	return map[string]any{
		"watch_id": watch.ID, "status": status, "mode": watch.Mode, "fail_fast": watch.FailFast,
		"note": watch.Note, "targets": receiptTargets, "next": next,
	}, ""
}
