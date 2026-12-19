package agentwake

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentcollect"
)

const (
	watchPending = "pending"
	watchReady   = "ready"
	watchSettled = "settled"
)

// AgentWatchMatch is one durable watch satisfied by currently uncollected
// terminal target generations.
type AgentWatchMatch struct {
	Watch  session.AgentWatch
	Events []session.AgentRun
	Claim  session.AgentWatchClaim
}

// PendingAgentWakeResult is the union of lifecycle work ready for a parent.
type PendingAgentWakeResult struct {
	Events  []session.AgentRun
	Barrier bool
	Watches []AgentWatchMatch
}

// Resolver supplies tools-package process state to watch evaluation.
type Resolver struct {
	Terminal    func(status string) bool
	OwnerGone   func(record session.AgentRun) bool
	LocalRecord func(id string) (session.AgentRun, bool)
}

func WatchClaims(matches []AgentWatchMatch) []session.AgentWatchClaim {
	if len(matches) == 0 {
		return nil
	}
	claims := make([]session.AgentWatchClaim, 0, len(matches))
	for _, match := range matches {
		if match.Claim.WatchID != "" {
			claims = append(claims, match.Claim)
		}
	}
	return claims
}

func WatchList(matches []AgentWatchMatch) []session.AgentWatch {
	if len(matches) == 0 {
		return nil
	}
	watches := make([]session.AgentWatch, 0, len(matches))
	for _, match := range matches {
		watches = append(watches, match.Watch)
	}
	return watches
}

func runEventKey(record session.AgentRun) string {
	return fmt.Sprintf("%s\x00%d", record.ID, record.RunGeneration)
}

func DedupeEvents(groups ...[]session.AgentRun) []session.AgentRun {
	seen := make(map[string]bool)
	var result []session.AgentRun
	for _, group := range groups {
		for _, event := range group {
			key := runEventKey(event)
			if seen[key] {
				continue
			}
			seen[key] = true
			result = append(result, event)
		}
	}
	return result
}

// PendingWatches evaluates durable watches for parent and retires watches
// whose exact targets are already consumed or superseded.
func PendingWatches(ctx context.Context, store session.AgentRunStore, parent string, resolver Resolver) ([]AgentWatchMatch, error) {
	if store == nil || parent == "" {
		return nil, nil
	}
	watchStore := session.AgentWatchStoreFrom(store)
	if watchStore == nil {
		return nil, nil
	}
	if parentStore, ok := store.(interface {
		Get(context.Context, string) (*session.Session, error)
	}); ok {
		sess, err := parentStore.Get(ctx, parent)
		if errors.Is(err, session.ErrNotFound) || errors.Is(err, sql.ErrNoRows) || (err == nil && (sess == nil || sess.Archived)) {
			if watches, listErr := watchStore.ListAgentWatches(ctx, parent); listErr == nil {
				for _, watch := range watches {
					if watch.State == session.AgentWatchStatePending && !watch.WakeSuppressed {
						_, _ = watchStore.RetireAgentWatch(ctx, watch.ID, parent)
					}
				}
			}
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
	watches, err := watchStore.ListAgentWatches(ctx, parent)
	if err != nil {
		return nil, err
	}
	var matches []AgentWatchMatch
	for _, watch := range watches {
		if watch.State != session.AgentWatchStatePending || watch.WakeSuppressed {
			continue
		}
		match, status, retire, err := evaluateWatch(ctx, store, parent, watch, resolver)
		if err != nil {
			return nil, err
		}
		if retire {
			if _, err := watchStore.RetireAgentWatch(ctx, watch.ID, parent); err != nil {
				return nil, fmt.Errorf("retire agent watch %s: %w", watch.ID, err)
			}
			continue
		}
		if status == watchReady {
			matches = append(matches, match)
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if !matches[i].Watch.CreatedAt.Equal(matches[j].Watch.CreatedAt) {
			return matches[i].Watch.CreatedAt.Before(matches[j].Watch.CreatedAt)
		}
		return matches[i].Watch.ID < matches[j].Watch.ID
	})
	return matches, nil
}

func watchTargetRecord(ctx context.Context, store session.AgentRunStore, parent string, target session.AgentWatchTarget, resolver Resolver) (session.AgentRun, bool, error) {
	var record session.AgentRun
	found := false
	if store != nil {
		row, err := store.GetAgentRun(ctx, target.ChildSessionID)
		if err == nil {
			record, found = row, true
		} else if !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, session.ErrNotFound) {
			return record, false, err
		}
	}
	if resolver.LocalRecord == nil {
		return record, found, nil
	}
	if local, ok := resolver.LocalRecord(target.ChildSessionID); ok && local.ParentSessionID == parent && local.RunGeneration >= target.RunGeneration {
		if !found || local.RunGeneration > record.RunGeneration {
			return local, true, nil
		}
		if local.RunGeneration == record.RunGeneration {
			if (resolver.Terminal(local.Status) && !resolver.Terminal(record.Status)) || local.UpdatedAt.After(record.UpdatedAt) {
				record, local = local, record
			}
			// A local snapshot can lag collection or notification in the store,
			// and vice versa. Suppression is monotonic within a generation.
			if record.CollectedAt.IsZero() {
				record.CollectedAt = local.CollectedAt
			}
			if record.NotifiedAt.IsZero() {
				record.NotifiedAt = local.NotifiedAt
			}
			record.WakeSuppressed = record.WakeSuppressed || local.WakeSuppressed || local.StopReason == "parent_stopped"
		}
	}
	return record, found, nil
}

func evaluateWatch(ctx context.Context, store session.AgentRunStore, parent string, watch session.AgentWatch, resolver Resolver) (AgentWatchMatch, string, bool, error) {
	var match AgentWatchMatch
	outstanding, failed, provisional := false, false, false
	var events []session.AgentRun
	for _, target := range watch.Targets {
		record, found, err := watchTargetRecord(ctx, store, parent, target, resolver)
		if err != nil {
			return match, "", false, err
		}
		if !found || record.ParentSessionID != parent || record.RunGeneration < target.RunGeneration {
			continue
		}
		if record.RunGeneration > target.RunGeneration {
			return match, watchSettled, true, nil
		}
		eligible := record.CollectedAt.IsZero() && record.NotifiedAt.IsZero() && !record.WakeSuppressed && record.StopReason != "parent_stopped"
		if !resolver.Terminal(record.Status) && resolver.OwnerGone(record) {
			record.Status = "interrupted"
			record.StopReason = "host_restarted"
		}
		if !resolver.Terminal(record.Status) {
			outstanding = true
			continue
		}
		if !eligible {
			continue
		}
		if !agentcollect.ScopeFrom(ctx).CollectedAt(record.ID, record.RunGeneration).IsZero() {
			provisional = true
			continue
		}
		failed = failed || record.Status != "completed"
		events = append(events, record)
	}
	if watch.Ready(outstanding, len(events) > 0, failed) {
		match.Watch = watch
		match.Events = events
		match.Claim = session.AgentWatchClaim{WatchID: watch.ID}
		return match, watchReady, false, nil
	}
	if !outstanding {
		// Do not durably retire based on a collection that may roll back.
		return match, watchSettled, !provisional, nil
	}
	return match, watchPending, false, nil
}

// AcknowledgeWatchesForParent marks exact pending watches notified.
func AcknowledgeWatchesForParent(ctx context.Context, store session.AgentRunStore, parent string, claims []session.AgentWatchClaim) error {
	if len(claims) == 0 {
		return nil
	}
	watchStore := session.AgentWatchStoreFrom(store)
	if watchStore == nil {
		return errors.New("agent watch store is unavailable")
	}
	for _, claim := range claims {
		if claim.WatchID == "" {
			continue
		}
		if _, err := watchStore.MarkAgentWatchNotified(ctx, claim.WatchID, parent, time.Now()); err != nil {
			return err
		}
	}
	return nil
}

// WatchesNeedAcknowledgment reports whether a retry could still acknowledge watches.
func WatchesNeedAcknowledgment(ctx context.Context, store session.AgentRunStore, parent string, watches []session.AgentWatchClaim) bool {
	watchStore := session.AgentWatchStoreFrom(store)
	if watchStore == nil {
		return len(watches) > 0
	}
	for _, claim := range watches {
		rows, err := watchStore.ListAgentWatches(ctx, parent)
		if err != nil {
			return true
		}
		for _, watch := range rows {
			if watch.ID != claim.WatchID {
				continue
			}
			if watch.State != session.AgentWatchStatePending || watch.WakeSuppressed {
				continue
			}
			superseded := false
			for _, target := range watch.Targets {
				row, err := store.GetAgentRun(ctx, target.ChildSessionID)
				if err != nil {
					if errors.Is(err, sql.ErrNoRows) || errors.Is(err, session.ErrNotFound) {
						continue
					}
					return true
				}
				if row.RunGeneration > target.RunGeneration {
					superseded = true
					break
				}
			}
			if !superseded {
				return true
			}
		}
	}
	return false
}

type watchHostKey struct{}

// HostSupported reports whether the context carries an automatic wake host.
func HostSupported(ctx context.Context, completionWake bool) bool {
	if supported, _ := ctx.Value(watchHostKey{}).(bool); supported {
		return true
	}
	return completionWake
}

// ContextWithWatchHost marks a host that can deliver durable watches.
func ContextWithWatchHost(ctx context.Context) context.Context {
	return context.WithValue(ctx, watchHostKey{}, true)
}
