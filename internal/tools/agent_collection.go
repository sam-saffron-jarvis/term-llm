package tools

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/session"
)

// AgentCollectionScope defers durable collection of child generations observed
// during a host lifecycle turn until that turn settles successfully. A failed
// or stopped lifecycle turn must leave its observations pending (and media
// retained) so the host can retry or suppress them explicitly.
type AgentCollectionScope struct {
	mu      sync.Mutex
	records map[string]session.AgentRun
	order   []string
}

type agentCollectionScopeKey struct{}

// WithAgentCollectionScope installs a provisional collection scope on ctx.
func WithAgentCollectionScope(ctx context.Context) (context.Context, *AgentCollectionScope) {
	scope := &AgentCollectionScope{records: make(map[string]session.AgentRun)}
	return context.WithValue(ctx, agentCollectionScopeKey{}, scope), scope
}

func agentCollectionScope(ctx context.Context) *AgentCollectionScope {
	if ctx == nil {
		return nil
	}
	scope, _ := ctx.Value(agentCollectionScopeKey{}).(*AgentCollectionScope)
	return scope
}

func agentCollectionKey(record session.AgentRun) string {
	return fmt.Sprintf("%s\x00%d", record.ID, record.RunGeneration)
}

func (s *AgentCollectionScope) add(record session.AgentRun) {
	if s == nil || record.ID == "" || !agentTerminal(record.Status) {
		return
	}
	key := agentCollectionKey(record)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.records[key]; exists {
		return
	}
	record.CollectedAt = time.Now()
	s.records[key] = record
	s.order = append(s.order, key)
}

// Provisional returns the observed generations in observation order.
func (s *AgentCollectionScope) Provisional() []session.AgentRun {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.order) == 0 {
		return nil
	}
	result := make([]session.AgentRun, 0, len(s.order))
	for _, key := range s.order {
		if record, ok := s.records[key]; ok {
			result = append(result, record)
		}
	}
	return result
}

// CommitAgentCollections durably collects every generation observed under the
// enclosing scope and marks local entries collected. It is idempotent so
// settlement retries can repeat it safely.
func CommitAgentCollections(ctx context.Context, store session.AgentRunStore) error {
	return agentCollectionScope(ctx).Commit(ctx, store)
}

// Commit durably collects every generation observed under this scope.
func (s *AgentCollectionScope) Commit(ctx context.Context, store session.AgentRunStore) error {
	return s.commit(ctx, store)
}

func (s *AgentCollectionScope) commit(ctx context.Context, store session.AgentRunStore) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	records := make([]session.AgentRun, 0, len(s.order))
	keys := make([]string, 0, len(s.order))
	for _, key := range s.order {
		if record, ok := s.records[key]; ok {
			records = append(records, record)
			keys = append(keys, key)
		}
	}
	s.mu.Unlock()
	for i, record := range records {
		at := record.CollectedAt
		if at.IsZero() {
			at = time.Now()
		}
		if store != nil {
			commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			var err error
			if delivery, ok := store.(session.AgentRunDeliveryStore); ok {
				err = delivery.CollectAgentRunGeneration(commitCtx, record.ID, record.RunGeneration, at)
			} else {
				err = store.CollectAgentRun(commitCtx, record.ID, at)
			}
			cancel()
			if err != nil {
				return fmt.Errorf("collect agent %s generation %d: %w", record.ID, record.RunGeneration, err)
			}
		}
		commitLocalCollection(record, at)
		s.mu.Lock()
		delete(s.records, keys[i])
		s.mu.Unlock()
	}
	s.mu.Lock()
	if len(s.records) == 0 {
		s.order = nil
	}
	s.mu.Unlock()
	return nil
}

func commitLocalCollection(record session.AgentRun, at time.Time) {
	value, ok := processAgentEntries.Load(record.ID)
	if !ok {
		return
	}
	e := value.(*agentEntry)
	e.manager.mu.Lock()
	if e.record.ParentSessionID == record.ParentSessionID && e.record.RunGeneration == record.RunGeneration {
		if e.record.CollectedAt.IsZero() {
			e.record.CollectedAt = at
		}
	}
	e.manager.mu.Unlock()
	e.manager.releaseCollected(e)
}
