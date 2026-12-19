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

const MaxNoteRunes = 1000

// Registration reports the state of a watch and the snapshots it pinned.
type Registration struct {
	ID, Status, Next string
	Targets          []session.AgentRun
}

// Register validates and stores one durable watch.
func Register(ctx context.Context, parent string, agentIDs []string, returnWhen string, failFast bool, note string, store session.AgentRunStore, resolver Resolver, getTarget func(context.Context, string, string) (session.AgentRun, error)) (Registration, error) {
	ids := make([]string, 0, len(agentIDs))
	seen := make(map[string]bool, len(agentIDs))
	for _, raw := range agentIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			return Registration{}, errors.New("agent_ids must contain non-empty IDs")
		}
		if seen[id] {
			return Registration{}, fmt.Errorf("agent_ids contains duplicate %q", id)
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if utf8.RuneCountInString(note) > MaxNoteRunes {
		return Registration{}, fmt.Errorf("note must be at most %d characters", MaxNoteRunes)
	}
	if agentctx.LifecycleRestricted(ctx) {
		return Registration{}, errors.New("this host lifecycle turn cannot register child watches")
	}
	watchStore := session.AgentWatchStoreFrom(store)
	if watchStore == nil {
		return Registration{}, errors.New("wait_agent watch mode requires durable session storage; use collect or peek on this host")
	}
	if !HostSupported(ctx, agentctx.CompletionWake(ctx) != nil) {
		return Registration{}, errors.New("wait_agent watch mode is unavailable on this host because it has no automatic parent wake; use collect or peek")
	}
	if parentStore, ok := store.(interface {
		Get(context.Context, string) (*session.Session, error)
	}); ok {
		sess, err := parentStore.Get(ctx, parent)
		if errors.Is(err, session.ErrNotFound) || errors.Is(err, sql.ErrNoRows) || (err == nil && (sess == nil || sess.Archived)) {
			return Registration{}, errors.New("wait_agent watch mode requires an active, unarchived parent session")
		}
		if err != nil {
			return Registration{}, err
		}
	}
	records := make([]session.AgentRun, 0, len(ids))
	targets := make([]session.AgentWatchTarget, 0, len(ids))
	for i, id := range ids {
		record, err := getTarget(ctx, id, parent)
		if err != nil {
			return Registration{}, fmt.Errorf("%s: %w", id, err)
		}
		records = append(records, record)
		targets = append(targets, session.AgentWatchTarget{ChildSessionID: id, RunGeneration: record.RunGeneration, Position: i})
	}
	now := time.Now()
	watch := session.AgentWatch{
		ID: session.NewID(), ParentSessionID: parent, Mode: returnWhen, FailFast: failFast,
		Note: note, State: session.AgentWatchStatePending, OwnerInstanceID: agentrun.CurrentOwner(), CreatedAt: now, UpdatedAt: now, Targets: targets,
	}
	if origin, ok := agentctx.QueueAgentOriginFromContext(ctx); ok && origin.SessionID == parent {
		watch.ParentResponseID = origin.ResponseID
	}
	if err := watchStore.CreateAgentWatch(ctx, watch); err != nil {
		return Registration{}, fmt.Errorf("register agent watch: %w", err)
	}
	result := Registration{ID: watch.ID, Status: watchPending, Targets: records}
	if _, status, retire, err := evaluateWatch(ctx, store, parent, watch, resolver); err == nil {
		result.Status = status
		if retire {
			_, _ = watchStore.RetireAgentWatch(ctx, watch.ID, parent)
		}
		if status == watchReady {
			if wake := agentctx.CompletionWake(ctx); wake != nil {
				wake(parent)
			}
		}
	}
	if result.Status == watchSettled {
		result.Next = "the watch is already settled and no wake is needed; proceed without waiting"
	} else {
		result.Next = "the host will wake this parent when the watch is satisfied; yield without blocking or finish the turn, then use wait_agent to collect results"
	}
	return result, nil
}
