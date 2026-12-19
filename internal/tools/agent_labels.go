package tools

import (
	"context"
	"sync"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentpolicy"
)

// saveLaunch persists a launched generation. A fresh run reserves its handle
// in the same transaction where supported; it is exposed only after commit.
func (m *agentManager) saveLaunch(e *agentEntry, record session.AgentRun, fresh bool) {
	if !fresh {
		m.save(record)
	} else if handle, saved := agentpolicy.ReserveHandle(m.store, record); !saved {
		m.save(record)
	} else if handle != "" {
		m.mu.Lock()
		e.record.Handle = handle
		m.mu.Unlock()
	}
}

func (m *agentManager) resolveAgentRefs(ctx context.Context, parent string, refs []string) ([]string, error) {
	return agentpolicy.ResolveRefs(ctx, m.store, parent, refs, func(id string) error {
		_, _, err := m.get(ctx, id, parent)
		return err
	}, errAgentNotFound)
}

// labelOnCommit binds one assignment change to a child generation before the
// steering instruction is enqueued. It applies once, only while that
// generation is current, and never replays the instruction.
func (m *agentManager) labelOnCommit(e *agentEntry, generation int64, label string) func() {
	var once sync.Once
	return func() { once.Do(func() { m.applyLabel(e, generation, label) }) }
}

func (m *agentManager) applyLabel(e *agentEntry, generation int64, label string) {
	m.mu.Lock()
	if e.record.RunGeneration != generation || e.record.Label == label {
		m.mu.Unlock()
		return
	}
	e.record.Label = label
	record := e.record
	record.Media = append([]core.MediaArtifact(nil), e.media...)
	store, runner := m.store, m.runner
	m.mu.Unlock()
	if !agentpolicy.PersistLabel(store, record) {
		m.save(record)
	}
	if observer, ok := runner.(agentpolicy.LabelObserver); ok {
		observer.AgentLabelChanged(record.ID, record.ParentSessionID)
	}
}
