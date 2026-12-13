package session

import (
	"context"
	"encoding/json"

	"github.com/term-llm/term-llm/internal/session/recall"
)

// Don't emulate unsupported projections on a legacy read-only database.
func (s *SQLiteStore) supportsRecall() bool {
	return s != nil && s.hasShare && s.hasCompactionSeq && s.hasCompactionCount && s.hasOrigin && s.hasMessageCompactionTail && s.hasMessageClientID && s.hasGeneratedTitles && s.hasLastMessageAt && s.hasLastUserMessageAt
}

func (s *SQLiteStore) RecallCapabilities(ctx context.Context, a recall.Access) (recall.Capabilities, error) {
	if !s.supportsRecall() {
		return recall.Capabilities{}, nil
	}
	return recall.Probe(ctx, s.queryDB(), a)
}

func (s *SQLiteStore) Recall(ctx context.Context, a recall.Access, req recall.Request) (json.RawMessage, error) {
	if !s.supportsRecall() {
		return nil, ErrTranscriptRevisionUnsupported
	}
	namespace, err := SessionInputStoreIdentity(s)
	if err != nil {
		return nil, err
	}
	a.StoreIdentity = namespace
	return recall.Execute(ctx, s.queryDB(), a, req)
}

func (s *LoggingStore) RecallCapabilities(ctx context.Context, a recall.Access) (recall.Capabilities, error) {
	if store, ok := s.Store.(recall.Store); ok {
		return store.RecallCapabilities(ctx, a)
	}
	return recall.Capabilities{}, nil
}

func (s *LoggingStore) Recall(ctx context.Context, a recall.Access, req recall.Request) (json.RawMessage, error) {
	if store, ok := s.Store.(recall.Store); ok {
		return store.Recall(ctx, a, req)
	}
	return nil, ErrTranscriptRevisionUnsupported
}
