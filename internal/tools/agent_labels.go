package tools

import (
	"context"
	"sync"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentpolicy"
)

// saveLaunch persists a generation; a fresh run reserves its handle atomically.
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

// labelOnCommit applies a label once, only while its generation is current.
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
	e.label.MarkDirty()
	id, parent, runner := e.record.ID, e.record.ParentSessionID, m.runner
	m.mu.Unlock()
	m.flushLabel(e) // on failure the label stays dirty; finish retries and retains the entry
	if observer, ok := runner.(agentpolicy.LabelObserver); ok {
		observer.AgentLabelChanged(id, parent)
	}
}

// flushLabel writes e's latest label if changed; snapshotLocked needs m.mu held.
func (m *agentManager) flushLabel(e *agentEntry) bool {
	return e.label.Flush(m.store, func() session.AgentRun {
		m.mu.Lock()
		defer m.mu.Unlock()
		return e.snapshotLocked()
	}, m.save)
}

func (e *agentEntry) snapshotLocked() session.AgentRun {
	record := e.record
	record.Media = append([]core.MediaArtifact(nil), e.media...)
	return record
}
