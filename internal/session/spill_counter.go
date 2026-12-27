package session

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"

	"github.com/term-llm/term-llm/internal/scratch"
	"github.com/term-llm/term-llm/internal/session/spilldb"
)

// SpillCounterStore is the optional session store interface for automatic spill numbering.
type SpillCounterStore interface {
	ReserveSpillNumber(ctx context.Context, sessionID string) (int64, error)
}

func (s *SQLiteStore) ReserveSpillNumber(ctx context.Context, sessionID string) (int64, error) {
	if s == nil || s.ReadOnly() || !s.hasSpillCounters {
		return 0, ErrNotFound
	}
	var reserved int64
	err := retryOnBusy(ctx, 5, func() error {
		n, err := spilldb.Reserve(ctx, s.db, sessionID)
		if err != nil {
			return err
		}
		reserved = n
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return reserved, err
}

// SpillNumberReserver adapts optional durable counter support for scratch scopes.
func SpillNumberReserver(store Store) func(context.Context, string) (int64, error) {
	if logging, ok := store.(*LoggingStore); ok {
		return SpillNumberReserver(logging.Store)
	}
	counters, ok := store.(SpillCounterStore)
	if !ok {
		return nil
	}
	return counters.ReserveSpillNumber
}

// ScratchStoreIdentity returns a stable store identity for writable retained local stores.
// It returns ok=false for nil, NoopStore, or read-only stores.
func ScratchStoreIdentity(store Store) (string, bool) {
	if store == nil {
		return "", false
	}
	if logging, ok := store.(*LoggingStore); ok {
		return ScratchStoreIdentity(logging.Store)
	}
	sqlite, ok := store.(*SQLiteStore)
	if !ok || sqlite == nil || sqlite.ReadOnly() || !sqlite.hasSpillCounters {
		return "", false
	}
	return sqlite.scratchStoreIdentity()
}

func (s *SQLiteStore) scratchStoreIdentity() (string, bool) {
	if s == nil || s.ReadOnly() {
		return "", false
	}
	path, err := ResolveDBPath(s.cfg.Path)
	if err != nil || strings.TrimSpace(path) == "" {
		return "", false
	}
	if path == ":memory:" || strings.Contains(path, "mode=memory") {
		s.storeInstanceMu.Lock()
		defer s.storeInstanceMu.Unlock()
		if s.inputInstanceID == "" {
			s.inputInstanceID = NewID()
		}
		return "memory:" + s.inputInstanceID, true
	}
	if resolvedDir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil && resolvedDir != "" {
		return filepath.Join(resolvedDir, filepath.Base(path)), true
	}
	return filepath.Clean(path), true
}

func (s *SQLiteStore) removeSessionScratch(sessionID string) {
	storeID, ok := s.scratchStoreIdentity()
	if !ok || strings.TrimSpace(sessionID) == "" {
		return
	}
	_ = scratch.RemoveSessionDir("", storeID, sessionID)
}
