package session

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session/modelusagedb"
)

// ModelUsage is durable per-model, per-kind token attribution for one session.
type ModelUsage = modelusagedb.Usage

// ModelUsageKind classifies why a model was billed inside a session.
type ModelUsageKind = modelusagedb.Kind

const (
	ModelUsageMain           = modelusagedb.Main
	ModelUsageGuardian       = modelusagedb.Guardian
	ModelUsageCompaction     = modelusagedb.Compaction
	ModelUsageSideQuestion   = modelusagedb.SideQuestion
	ModelUsageHandover       = modelusagedb.Handover
	ModelUsageSubagent       = modelusagedb.Subagent
	ModelUsageCacheKeepalive = modelusagedb.CacheKeepalive

	// UnknownUsageModel labels rows recorded before the billing model was resolved.
	UnknownUsageModel = modelusagedb.UnknownModel
)

// NewModelUsage attributes u to model, with the turns and tool calls behind it.
func NewModelUsage(model string, kind ModelUsageKind, u core.Usage, llmTurns, toolCalls int) ModelUsage {
	return modelusagedb.New(model, kind, u, llmTurns, toolCalls)
}

// RecordModelUsage accumulates one model's share of a session's spend.
// It is additive and idempotent per call, never a replacement, so concurrent
// helper and subagent callbacks cannot clobber each other.
func (s *SQLiteStore) RecordModelUsage(ctx context.Context, sessionID string, usage ModelUsage) error {
	sessionID = strings.TrimSpace(sessionID)
	// Clamp first: an entry whose only counters are negative carries no work,
	// and would otherwise insert a row of zeros.
	usage = usage.Normalized()
	if sessionID == "" || usage.RecordsNoWork() {
		return nil
	}
	return retryOnBusy(ctx, 5, func() error {
		_, err := s.db.ExecContext(ctx, modelusagedb.RecordSQL,
			sessionID, usage.Model, string(usage.Kind),
			usage.InputTokens, usage.OutputTokens, usage.CachedInputTokens, usage.CacheWriteTokens, usage.CacheWrite1hTokens, usage.WebSearchRequests,
			usage.LLMTurns, usage.ToolCalls, usage.LLMMS, usage.ToolMS, time.Now())
		if err != nil {
			return fmt.Errorf("record model usage: %w", err)
		}
		return nil
	})
}

// ListModelUsage returns the recorded per-model attribution for a session,
// ordered by total tokens descending so the dominant model reads first.
func (s *SQLiteStore) ListModelUsage(ctx context.Context, sessionID string) ([]ModelUsage, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil
	}
	// The primary key's leading column serves the session lookup, so no extra
	// index is carried for it.
	rows, err := s.db.QueryContext(ctx, modelusagedb.ListSQL(s.db, s.ReadOnly()), sessionID)
	if err != nil {
		return nil, fmt.Errorf("list model usage: %w", err)
	}
	defer rows.Close()

	var out []ModelUsage
	for rows.Next() {
		var entry ModelUsage
		var kind string
		if err := rows.Scan(&entry.Model, &kind, &entry.InputTokens, &entry.OutputTokens,
			&entry.CachedInputTokens, &entry.CacheWriteTokens, &entry.CacheWrite1hTokens, &entry.WebSearchRequests, &entry.LLMTurns, &entry.ToolCalls,
			&entry.LLMMS, &entry.ToolMS); err != nil {
			return nil, fmt.Errorf("scan model usage: %w", err)
		}
		entry.Kind = ModelUsageKind(kind)
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read model usage: %w", err)
	}
	return out, nil
}

// ChildWebSearches returns the billed web searches recorded for each child of a
// session. Session rows only total tokens, so their cost needs these as well.
func ChildWebSearches(ctx context.Context, store Store, parentID string) (map[string]int, error) {
	switch s := store.(type) {
	case *LoggingStore:
		return ChildWebSearches(ctx, s.Store, parentID)
	case *SQLiteStore:
		return modelusagedb.ChildWebSearches(ctx, s.db, parentID)
	}
	return nil, nil
}
