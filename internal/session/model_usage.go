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
			usage.Billing.Provider, usage.Billing.PriceModel, string(usage.Billing.Mode), usage.Billing.ReportedCostUSD,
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
	return modelusagedb.List(ctx, s.queryDB(), s.ReadOnly(), sessionID)
}

// UsageTreeSession is one session of a delegation tree with its recorded usage.
type UsageTreeSession = modelusagedb.TreeSession

// UsageTree returns a session followed by everything it delegated, at any
// depth. ok is false for a store that cannot answer.
func UsageTree(ctx context.Context, store Store, rootID string, details bool) (tree []UsageTreeSession, ok bool, err error) {
	switch s := store.(type) {
	case *LoggingStore:
		return UsageTree(ctx, s.Store, rootID, details)
	case *SQLiteStore:
		tree, err = modelusagedb.Tree(ctx, s.queryDB(), s.ReadOnly(), rootID, details)
		return tree, true, err
	}
	return nil, false, nil
}

// DelegationAncestors returns the sessions a session was delegated from.
func DelegationAncestors(ctx context.Context, store Store, sessionID string) ([]string, error) {
	switch s := store.(type) {
	case *LoggingStore:
		return DelegationAncestors(ctx, s.Store, sessionID)
	case *SQLiteStore:
		return modelusagedb.Ancestors(ctx, s.queryDB(), sessionID)
	}
	return nil, nil
}

// ChildWebSearches returns the billed web searches recorded for each child of a
// session. Session rows only total tokens, so their cost needs these as well.
func ChildWebSearches(ctx context.Context, store Store, parentID string) (map[string]int, error) {
	switch s := store.(type) {
	case *LoggingStore:
		return ChildWebSearches(ctx, s.Store, parentID)
	case *SQLiteStore:
		return modelusagedb.ChildWebSearches(ctx, s.queryDB(), parentID)
	}
	return nil, nil
}
