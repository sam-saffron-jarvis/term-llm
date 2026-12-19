package tools

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/formatutil"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
	"github.com/term-llm/term-llm/internal/session"
)

// AgentAcknowledgedSteering is implemented by hosts that can report when one
// specific steering instruction is committed into a live child run. The host
// must register onCommit before enqueueing, call it at most once on the
// matching commit, and discard it if the run ends first. A labeled steer is
// rejected on hosts without this capability.
type AgentAcknowledgedSteering interface {
	SteerAgentAcknowledged(id, instructions string, onCommit func()) (string, string)
}

// AgentLabelObserver is optionally implemented by runners whose hosts cache
// child presentation, so an applied assignment invalidates it.
type AgentLabelObserver interface {
	AgentLabelChanged(childID, parentID string)
}

// normalizedLabel keeps omission/null (nil) distinct from a clear (""). The
// caller has already rejected invalid labels.
func normalizedLabel(label *string) *string {
	if label == nil {
		return nil
	}
	normalized := formatutil.NormalizeDisplayLabel(*label)
	return &normalized
}

// retryLabelAdvice preserves the requested assignment in retry guidance
// without presenting it as accepted.
func retryLabelAdvice(label *string) string {
	normalized := normalizedLabel(label)
	if normalized == nil {
		return ""
	}
	return fmt.Sprintf(" The label was NOT changed; include \"label\":%q when retrying.", *normalized)
}

// labelOnCommit binds one assignment change to a child generation before the
// steering instruction is enqueued. It applies once, only while that
// generation is current, and never replays the instruction.
func (m *agentManager) labelOnCommit(e *agentEntry, generation int64, label string) func() {
	var once sync.Once
	return func() {
		once.Do(func() { m.applyLabel(e, generation, label) })
	}
}

func (m *agentManager) applyLabel(e *agentEntry, generation int64, label string) {
	m.mu.Lock()
	if e.record.RunGeneration != generation {
		m.mu.Unlock()
		return
	}
	changed := e.record.Label != label
	e.record.Label = label
	record := e.record
	record.Media = append([]core.MediaArtifact(nil), e.media...)
	store, runner := m.store, m.runner
	m.mu.Unlock()
	if !changed {
		return
	}
	if !persistLabel(store, record) {
		m.save(record)
	}
	if observer, ok := runner.(AgentLabelObserver); ok {
		observer.AgentLabelChanged(record.ID, record.ParentSessionID)
	}
}

// persistLabel writes the label of record's exact generation, which an
// ordinary upsert of an existing generation deliberately preserves.
func persistLabel(store session.AgentRunStore, record session.AgentRun) bool {
	labels, ok := store.(session.AgentRunLabelStore)
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := labels.SetAgentRunLabel(ctx, record.ID, record.RunGeneration, record.Label); err != nil {
		runtimeoutput.Logf("agent run %s label persistence failed: %v", record.ID, err)
	}
	return true
}
