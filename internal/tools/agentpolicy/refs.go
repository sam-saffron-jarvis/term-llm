package agentpolicy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/term-llm/term-llm/internal/formatutil"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
	"github.com/term-llm/term-llm/internal/session"
)

// ErrUnknownChild is the fail-closed answer for any reference that is not an
// exact ID or handle of this parent's own child.
const ErrUnknownChild = "agent not found for this parent session; use an exact ID or handle from list_agents"

// AcknowledgedSteering is implemented by hosts that can report when one
// specific steering instruction is committed into a live child run. The host
// must register onCommit before enqueueing, call it at most once on the
// matching commit, and discard it if the run ends first. A labeled steer is
// rejected on hosts without this capability.
type AcknowledgedSteering interface {
	SteerAgentAcknowledged(id, instructions string, onCommit func()) (string, string)
}

// LabelObserver is optionally implemented by runners whose hosts cache child
// presentation, so an applied assignment invalidates it.
type LabelObserver interface {
	AgentLabelChanged(childID, parentID string)
}

// ResolveRefs maps exact child IDs or handles to canonical IDs in parent's own
// namespace before any lifecycle action. lookup reports whether an ID is
// parent's child, returning notFound for a miss. The whole list is validated
// first: unknown, foreign, ambiguous or duplicate targets fail the call.
func ResolveRefs(ctx context.Context, store session.AgentRunStore, parent string, refs []string, lookup func(id string) error, notFound error) ([]string, error) {
	ids := make([]string, 0, len(refs))
	seen := make(map[string]string, len(refs))
	for _, ref := range refs {
		id, err := resolveRef(ctx, store, parent, ref, lookup, notFound)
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

func resolveRef(ctx context.Context, store session.AgentRunStore, parent, ref string, lookup func(string) error, notFound error) (string, error) {
	byID, byHandle := "", ""
	idErr := lookup(ref)
	if idErr == nil {
		byID = ref
	}
	if handles, ok := store.(session.AgentHandleStore); ok && session.ValidAgentHandle(ref) {
		child, err := handles.ResolveAgentHandle(ctx, parent, ref)
		switch {
		case err == nil:
			// Re-check the binding through the ordinary parent-scoped lookup.
			if lookup(child) == nil {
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
	case !errors.Is(idErr, notFound):
		return "", fmt.Errorf("%s: %w", ref, idErr)
	}
	return "", fmt.Errorf("%s: %s", ref, ErrUnknownChild)
}

// ReserveHandle persists a brand-new run together with its handle where the
// store supports it, so the handle exists before any reader sees the run.
// saved is false when the caller must use its ordinary ID-only save; a handle
// is never minted later.
func ReserveHandle(store session.AgentRunStore, record session.AgentRun) (handle string, saved bool) {
	handles, ok := store.(session.AgentHandleStore)
	if !ok || record.ParentSessionID == "" {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handle, err := handles.CreateAgentRunWithHandle(ctx, record, session.NewAgentHandle)
	if err != nil {
		if !errors.Is(err, session.ErrAgentHandlesUnsupported) {
			runtimeoutput.Logf("agent run %s handle reservation failed: %v", record.ID, err)
		}
		return "", false
	}
	return handle, true
}

// LabelSync serializes one child's label writes. An ordinary upsert of an
// existing generation deliberately preserves the stored label, so a changed
// label stays dirty until a write of the latest snapshot succeeds. The zero
// value is clean.
type LabelSync struct {
	mu    sync.Mutex
	dirty atomic.Bool
}

// MarkDirty records that the in-memory label must be written.
func (l *LabelSync) MarkDirty() { l.dirty.Store(true) }

// Flush writes the latest snapshot's label when dirty and reports whether
// nothing remains unsaved. Stores without label writes take the full latest
// row through save. A failed write stays dirty for the next flush.
func (l *LabelSync) Flush(store session.AgentRunStore, snapshot func() session.AgentRun, save func(session.AgentRun) bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.dirty.Swap(false) {
		return true
	}
	record := snapshot()
	ok := false
	if labels, supported := store.(session.AgentRunLabelStore); supported {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := labels.SetAgentRunLabel(ctx, record.ID, record.RunGeneration, record.Label)
		cancel()
		if ok = err == nil; !ok {
			runtimeoutput.Logf("agent run %s label persistence failed: %v", record.ID, err)
		}
	} else {
		ok = save(record)
	}
	if !ok {
		l.dirty.Store(true)
	}
	return ok
}

// NormalizedLabel keeps omission/null (nil) distinct from a clear (""). The
// caller has already rejected invalid labels.
func NormalizedLabel(label *string) *string {
	if label == nil {
		return nil
	}
	normalized := formatutil.NormalizeDisplayLabel(*label)
	return &normalized
}

// RetryLabelAdvice preserves a requested assignment in retry guidance without
// presenting it as accepted.
func RetryLabelAdvice(label *string) string {
	if normalized := NormalizedLabel(label); normalized != nil {
		return fmt.Sprintf(" The label was NOT changed; include \"label\":%q when retrying.", *normalized)
	}
	return ""
}

// ContinueLabelError rejects a label change that cannot be delivered: invalid
// labels, and labels without instructions for queued or running children.
func ContinueLabelError(label *string, status, instructions string) error {
	if label == nil {
		return nil
	}
	if err := formatutil.ValidDisplayLabel(*label); err != nil {
		return err
	}
	switch status {
	case "queued", "running", "awaiting_approval":
		if strings.TrimSpace(instructions) == "" {
			return errors.New("label requires nonblank instructions while the agent is queued or running; it was not changed")
		}
	}
	return nil
}
