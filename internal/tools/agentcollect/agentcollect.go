package agentcollect

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/session"
)

// Hooks supplies tools-package terminal and local-state callbacks.
type Hooks struct {
	Terminal    func(string) bool
	CommitLocal func(session.AgentRun, time.Time)
}

// Scope defers durable collection of child generations observed during a host
// lifecycle turn until that turn settles successfully.
type Scope struct {
	mu      sync.Mutex
	records map[string]session.AgentRun
	order   []string
	hooks   Hooks
}

type scopeKey struct{}

// WithScope installs a provisional collection scope on ctx.
func WithScope(ctx context.Context, hooks Hooks) (context.Context, *Scope) {
	scope := &Scope{records: make(map[string]session.AgentRun), hooks: hooks}
	return context.WithValue(ctx, scopeKey{}, scope), scope
}

// ScopeFrom returns the scope installed by WithScope, if any.
func ScopeFrom(ctx context.Context) *Scope {
	if ctx == nil {
		return nil
	}
	scope, _ := ctx.Value(scopeKey{}).(*Scope)
	return scope
}

func collectionKey(record session.AgentRun) string {
	return fmt.Sprintf("%s\x00%d", record.ID, record.RunGeneration)
}

// Add records one observed terminal generation provisionally.
func (s *Scope) Add(record session.AgentRun) {
	if s == nil || record.ID == "" || (s.hooks.Terminal != nil && !s.hooks.Terminal(record.Status)) {
		return
	}
	key := collectionKey(record)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.records[key]; exists {
		return
	}
	record.CollectedAt = time.Now()
	s.records[key] = record
	s.order = append(s.order, key)
}

// CollectedAt returns the provisional collection time for one exact generation.
func (s *Scope) CollectedAt(id string, generation int64) time.Time {
	if s == nil || id == "" {
		return time.Time{}
	}
	key := collectionKey(session.AgentRun{ID: id, RunGeneration: generation})
	s.mu.Lock()
	defer s.mu.Unlock()
	if record, ok := s.records[key]; ok {
		return record.CollectedAt
	}
	return time.Time{}
}

// Provisional returns observed generations in observation order.
func (s *Scope) Provisional() []session.AgentRun {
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

// Commit durably collects every generation observed under the context scope.
func Commit(ctx context.Context, store session.AgentRunStore) error {
	return ScopeFrom(ctx).Commit(ctx, store)
}

// Commit durably collects every generation observed under this scope.
func (s *Scope) Commit(ctx context.Context, store session.AgentRunStore) error {
	return s.commit(ctx, store)
}

func (s *Scope) commit(ctx context.Context, store session.AgentRunStore) error {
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
		if s.hooks.CommitLocal != nil {
			s.hooks.CommitLocal(record, at)
		}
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
