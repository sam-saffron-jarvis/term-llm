package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/term-llm/term-llm/internal/session/compactiondb"
	"github.com/term-llm/term-llm/internal/session/promptwindowdb"
)

// PromptWindow aliases the durable prompt-window snapshot record.
type PromptWindow = promptwindowdb.Window

// PromptWindowBinding aliases the normalized (agent, runtime_dir) binding.
type PromptWindowBinding = promptwindowdb.Binding

// PromptWindowState aliases the durable prompt-window lifecycle state.
type PromptWindowState = promptwindowdb.State

const (
	PromptWindowNone        = promptwindowdb.StateNone
	PromptWindowPinned      = promptwindowdb.StatePinned
	PromptWindowInvalidated = promptwindowdb.StateInvalidated
)

// NormalizePromptWindowBinding returns a normalized binding for prompt-window CAS.
func NormalizePromptWindowBinding(agent, runtimeDir string) PromptWindowBinding {
	return promptwindowdb.NormalizeBinding(agent, runtimeDir)
}

// WithPromptWindowRefreshCommit attaches prompt-window CAS/pin instructions to
// a RefreshSessionInputs context.
func WithPromptWindowRefreshCommit(ctx context.Context, binding PromptWindowBinding, force bool) context.Context {
	return promptwindowdb.WithRefreshCommit(ctx, binding, force)
}

// WithCompactionPromptWindow attaches a new prompt-window pin to commit
// atomically with a compaction boundary when store supports prompt windows.
func WithCompactionPromptWindow(ctx context.Context, store Store, prompt string, binding PromptWindowBinding) context.Context {
	if !SupportsPromptWindow(store) {
		return ctx
	}
	return promptwindowdb.WithCompactionPin(ctx, prompt, binding)
}

// PromptWindowStore exposes durable prompt-window operations on a session store.
type PromptWindowStore interface {
	LoadPromptWindow(ctx context.Context, sessionID string) (PromptWindow, error)
	ResolveOrSeedPromptWindow(ctx context.Context, sessionID string, binding PromptWindowBinding) (PromptWindow, bool, error)
	PinPromptWindow(ctx context.Context, sessionID, prompt string, binding PromptWindowBinding, force bool) (PromptWindow, error)
	InvalidatePromptWindow(ctx context.Context, sessionID string) error
}

// AsPromptWindowStore unwraps decorators and returns the writable prompt-window
// store when supported.
func AsPromptWindowStore(store Store) (PromptWindowStore, bool) {
	if logging, ok := store.(*LoggingStore); ok {
		return AsPromptWindowStore(logging.Store)
	}
	if sqlite, ok := store.(*SQLiteStore); ok {
		if sqlite == nil || sqlite.ReadOnly() || !sqlite.hasPromptWindow {
			return nil, false
		}
		return sqlite, true
	}
	pw, ok := store.(PromptWindowStore)
	return pw, ok
}

// SupportsPromptWindow reports whether store persists durable prompt windows.
func SupportsPromptWindow(store Store) bool {
	_, ok := AsPromptWindowStore(store)
	return ok
}

// InvalidatePromptWindow marks a session's durable prompt window invalidated
// when the store supports prompt windows. Missing sessions are ignored.
func InvalidatePromptWindow(ctx context.Context, store Store, sessionID string) error {
	pw, ok := AsPromptWindowStore(store)
	if !ok || sessionID == "" {
		return nil
	}
	err := pw.InvalidatePromptWindow(ctx, sessionID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// PinPromptWindow persists a pinned prompt window when the store supports it.
func PinPromptWindow(ctx context.Context, store Store, sessionID, prompt string, binding PromptWindowBinding, force bool) (PromptWindow, error) {
	pw, ok := AsPromptWindowStore(store)
	if !ok || sessionID == "" {
		return PromptWindow{State: PromptWindowPinned, Prompt: prompt, Agent: binding.Agent, RuntimeDir: binding.RuntimeDir}, nil
	}
	return pw.PinPromptWindow(ctx, sessionID, prompt, binding, force)
}

// LoadPromptWindow loads the durable prompt-window record for sessionID.
func (s *SQLiteStore) LoadPromptWindow(ctx context.Context, sessionID string) (PromptWindow, error) {
	if s == nil || !s.hasPromptWindow {
		return PromptWindow{State: PromptWindowNone}, nil
	}
	return promptwindowdb.LoadTx(ctx, s.queryDB(), sessionID)
}

// ResolveOrSeedPromptWindow returns a matching pinned prompt window, or seeds
// one atomically from a legacy session's saved leading system message.
func (s *SQLiteStore) ResolveOrSeedPromptWindow(ctx context.Context, sessionID string, binding PromptWindowBinding) (PromptWindow, bool, error) {
	if s == nil || !s.hasPromptWindow {
		return PromptWindow{State: PromptWindowNone}, false, nil
	}
	binding = promptwindowdb.NormalizeBinding(binding.Agent, binding.RuntimeDir)
	// Fast lock-free read when already pinned or invalidated.
	existing, err := promptwindowdb.LoadTx(ctx, s.queryDB(), sessionID)
	if err != nil {
		return PromptWindow{}, false, err
	}
	if existing.State != PromptWindowNone {
		return existing, existing.Matches(binding), nil
	}
	if s.ReadOnly() {
		text, found, err := promptwindowdb.FindLegacyLeadingSystemTx(ctx, s.queryDB(), sessionID, s.hasCompactionSeq, s.hasCompactionCount)
		if errors.Is(err, sql.ErrNoRows) {
			return PromptWindow{}, false, ErrNotFound
		}
		if err != nil || !found {
			return PromptWindow{State: PromptWindowNone}, false, err
		}
		return PromptWindow{State: PromptWindowPinned, Prompt: text, Agent: binding.Agent, RuntimeDir: binding.RuntimeDir}, true, nil
	}
	var out PromptWindow
	var hit bool
	err = retryOnBusy(ctx, 5, func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET id = id WHERE 0"); err != nil {
			return fmt.Errorf("lock prompt window writer: %w", err)
		}
		out, hit, err = promptwindowdb.SeedLegacyTx(ctx, tx, sessionID, binding, s.hasCompactionSeq, s.hasCompactionCount)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return tx.Commit()
	})
	return out, hit, err
}

// PinPromptWindow records a pinned prompt snapshot using transactional CAS
// unless force is true.
func (s *SQLiteStore) PinPromptWindow(ctx context.Context, sessionID, prompt string, binding PromptWindowBinding, force bool) (PromptWindow, error) {
	if s == nil || s.ReadOnly() || !s.hasPromptWindow {
		return PromptWindow{State: PromptWindowNone}, nil
	}
	var out PromptWindow
	err := retryOnBusy(ctx, 5, func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET id = id WHERE 0"); err != nil {
			return fmt.Errorf("lock prompt window writer: %w", err)
		}
		var changed bool
		var commitErr error
		out, changed, commitErr = promptwindowdb.CommitCASTx(ctx, tx, sessionID, prompt, binding, force)
		if errors.Is(commitErr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if commitErr != nil {
			return commitErr
		}
		// An explicit TUI replacement can change the prefix without an active
		// leading system row. Never import its old continuation on restart.
		if changed {
			if _, err := tx.ExecContext(ctx, compactiondb.ResetProviderStateSQL, sessionID); err != nil {
				return fmt.Errorf("reset provider for prompt change: %w", err)
			}
		}
		return tx.Commit()
	})
	return out, err
}

// InvalidatePromptWindow marks sessionID's prompt window invalidated so later
// resumes resolve fresh instead of resurrecting an older leading system row.
func (s *SQLiteStore) InvalidatePromptWindow(ctx context.Context, sessionID string) error {
	if s == nil || s.ReadOnly() || !s.hasPromptWindow {
		return nil
	}
	return retryOnBusy(ctx, 5, func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := promptwindowdb.InvalidateTx(ctx, tx, sessionID); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		return tx.Commit()
	})
}
