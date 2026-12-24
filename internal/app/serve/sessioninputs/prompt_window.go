package sessioninputs

import (
	"context"
	"errors"

	"github.com/term-llm/term-llm/internal/session"
)

// ResolveOrSeedDurablePrompt reads a session's durable prompt window for
// binding, seeding it once from a legacy session's saved leading system row
// when applicable. Missing sessions return hit=false, err=nil.
func ResolveOrSeedDurablePrompt(ctx context.Context, store session.Store, id string, binding SessionInputBinding) (string, bool, error) {
	pw, ok := session.AsPromptWindowStore(store)
	if !ok || id == "" {
		return "", false, nil
	}
	window, hit, err := pw.ResolveOrSeedPromptWindow(ctx, id, session.NormalizePromptWindowBinding(binding.Agent, binding.Dir))
	if errors.Is(err, session.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !hit {
		return "", false, nil
	}
	return window.Prompt, true, nil
}

// UpdatePrompt publishes a newly committed prompt (for example after host
// compaction) into the coordinator's ready selection for id, preserving the
// current tool setting and agent generation so subsequent turns never
// re-project the pre-compaction prompt.
func (c *SessionInputCoordinator) UpdatePrompt(store session.Store, id string, binding SessionInputBinding, prompt string) *SessionInputSelection {
	key, err := sessionInputKey(store, id)
	if err != nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// Admission checks the entry identity after taking the idle lock. Never
	// mutate a published entry: a ticket for the old prompt must become stale.
	pair := SessionInputSelection{BasePrompt: prompt, Prompt: prompt, PromptFrozen: true}
	next := &sessionInputEntry{binding: binding, agentGeneration: c.agentGenerations[binding.Agent]}
	if old := c.readyLocked(key); old != nil {
		next.binding, next.agentGeneration = old.binding, old.agentGeneration
		pair.Tools = old.selection.Tools
	}
	next.selection = c.internLocked(pair)
	if elected := c.entries[key]; elected != nil && elected.selection == nil {
		// Keep the pending tool refresh. If it fails, fall back to the new
		// window, not the pre-compaction selection.
		elected.previous = next
	} else {
		c.entries[key] = next
	}
	return next.selection
}
