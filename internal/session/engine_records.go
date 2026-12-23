package session

import (
	"context"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session/compactiondb"
)

// engineRecords keeps core.SessionRecords next to the provider checkpoints.
type engineRecords struct{ store *SQLiteStore }

// EngineRecords returns where engines keep their session records in store, or
// nil without writable session storage.
func EngineRecords(store Store) core.SessionRecordStore {
	switch s := store.(type) {
	case *LoggingStore:
		return EngineRecords(s.Store)
	case *SQLiteStore:
		if s != nil && !s.ReadOnly() {
			return engineRecords{s}
		}
	}
	return nil
}

func (r engineRecords) LoadSessionRecord(ctx context.Context, sessionID, name string) ([]byte, error) {
	return r.store.LoadProviderState(ctx, sessionID, compactiondb.EngineRecordPrefix+name)
}

func (r engineRecords) SaveSessionRecord(ctx context.Context, sessionID, name string, record []byte) error {
	return r.store.SaveProviderState(ctx, sessionID, compactiondb.EngineRecordPrefix+name, record)
}

// RecordPromptWarm adds the spend to the session without counting a turn.
func (r engineRecords) RecordPromptWarm(ctx context.Context, sessionID, model string, u core.Usage) error {
	if err := r.store.UpdateMetrics(ctx, sessionID, 0, 0, u.InputTokens, u.OutputTokens, u.CachedInputTokens, u.CacheWriteTokens); err != nil {
		return err
	}
	return r.store.RecordModelUsage(ctx, sessionID, NewModelUsage(model, ModelUsageCacheKeepalive, u, 0, 0))
}
