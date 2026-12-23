package engine

import (
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// CompactionResult describes what happened during compaction.
type CompactionResult struct {
	Summary        string
	CacheRoutingID string // Cache routing ID for the new active context (see core.Request).
	NewMessages    []core.Message
	OriginalCount  int
	CompactedCount int
	Model          string     // Model used by the helper LLM call.
	Usage          core.Usage // Token usage/cost of the helper LLM call that produced the summary.
	Info           *core.CompactionInfo
}

// describe records what the compaction did on its summary message, once.
func (r *CompactionResult) describe(kind string, before []core.Message, size func([]core.Message) int) {
	if r == nil || r.Info != nil {
		return
	}
	r.Info = core.AttachCompactionInfo(r.NewMessages, isInternalCompactionSummaryText, core.CompactionInfo{
		Kind: kind, BeforeTokens: size(before), AfterTokens: size(r.NewMessages), Model: r.Model,
		InputTokens: r.Usage.InputTokens + r.Usage.CachedInputTokens + r.Usage.CacheWriteTokens, OutputTokens: r.Usage.OutputTokens,
	})
}

// EnsureCacheRoutingID returns the result's cache routing ID, generating one for callers
// that construct a result without using CompactionResultFromBriefPrepared.
func (r *CompactionResult) EnsureCacheRoutingID() string {
	if r.CacheRoutingID == "" {
		r.CacheRoutingID = newCacheRoutingID()
	}
	return r.CacheRoutingID
}

func newCacheRoutingID() string {
	// Match the timestamp and random suffix of session IDs without importing session.
	var suffix [8]byte
	rand.Read(suffix[:])
	return time.Now().Format("20060102-150405") + "-" + hex.EncodeToString(suffix[:])
}
