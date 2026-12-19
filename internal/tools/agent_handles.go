package tools

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/term-llm/term-llm/internal/runtimeoutput"
	"github.com/term-llm/term-llm/internal/session"
)

// errUnknownChildReference is the fail-closed answer for any reference that is
// not an exact ID or handle of this parent's own child.
const errUnknownChildReference = "agent not found for this parent session; use an exact ID or handle from list_agents"

// saveInitial persists a brand-new run. Where the store supports it, the run
// and its handle reservation commit together before the handle is exposed to
// any reader, including the process registry. Unsupported storage or a
// storage error keeps the existing ID-only path; the handle is never minted
// later.
func (m *agentManager) saveInitial(e *agentEntry, record session.AgentRun) {
	handles, ok := m.store.(session.AgentHandleStore)
	if !ok || record.ParentSessionID == "" {
		m.save(record)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handle, err := handles.CreateAgentRunWithHandle(ctx, record, session.NewAgentHandle)
	if err != nil {
		if !errors.Is(err, session.ErrAgentHandlesUnsupported) {
			runtimeoutput.Logf("agent run %s handle reservation failed: %v", record.ID, err)
		}
		m.save(record)
		return
	}
	if handle == "" {
		return
	}
	m.mu.Lock()
	e.record.Handle = handle
	m.mu.Unlock()
}

// resolveAgentRefs maps exact child IDs or handles to canonical IDs in this
// parent's own namespace, before any lifecycle action. The whole list is
// validated first: unknown, foreign, ambiguous or duplicate targets fail the
// call with no partial effect.
func (m *agentManager) resolveAgentRefs(ctx context.Context, parent string, refs []string) ([]string, error) {
	ids := make([]string, 0, len(refs))
	seen := make(map[string]string, len(refs))
	for _, ref := range refs {
		id, err := m.resolveAgentRef(ctx, parent, ref)
		if err != nil {
			return nil, err
		}
		if first, duplicate := seen[id]; duplicate {
			return nil, fmt.Errorf("%q and %q identify the same child; list each child once", first, ref)
		}
		seen[id] = ref
		ids = append(ids, id)
	}
	return ids, nil
}

func (m *agentManager) resolveAgentRef(ctx context.Context, parent, ref string) (string, error) {
	byID := ""
	_, _, idErr := m.get(ctx, ref, parent)
	if idErr == nil {
		byID = ref
	}
	byHandle := ""
	if handles, ok := m.store.(session.AgentHandleStore); ok && session.ValidAgentHandle(ref) {
		child, err := handles.ResolveAgentHandle(ctx, parent, ref)
		switch {
		case err == nil:
			// Re-check the binding through the ordinary parent-scoped lookup.
			if _, _, getErr := m.get(ctx, child, parent); getErr == nil {
				byHandle = child
			}
		case !errors.Is(err, sql.ErrNoRows):
			return "", fmt.Errorf("%s: %w", ref, err)
		}
	}
	switch {
	case byID != "" && byHandle != "" && byID != byHandle:
		return "", fmt.Errorf("%s: ambiguous child reference; use the canonical agent_id from list_agents", ref)
	case byHandle != "":
		return byHandle, nil
	case byID != "":
		return byID, nil
	}
	if idErr != nil && !errors.Is(idErr, errAgentNotFound) {
		return "", fmt.Errorf("%s: %w", ref, idErr)
	}
	return "", fmt.Errorf("%s: %s", ref, errUnknownChildReference)
}
