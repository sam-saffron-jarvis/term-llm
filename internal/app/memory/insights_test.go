package memory

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	memorydb "github.com/term-llm/term-llm/internal/memory"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestCountInsightMaintenancePreviews(t *testing.T) {
	ctx := context.Background()
	store, err := memorydb.NewStore(memorydb.Config{Path: filepath.Join(t.TempDir(), "memory.db")})
	must.NoErr(t, err, "NewStore")
	defer store.Close()

	old := time.Now().Add(-60 * 24 * time.Hour).UTC()
	must.NoErr(t, store.CreateInsight(ctx, &memorydb.Insight{
		Agent:          "jarvis",
		Content:        "Old low-confidence insight",
		Category:       "workflow",
		Confidence:     0.2,
		CreatedAt:      old,
		LastReinforced: old,
	}), "CreateInsight old")
	must.NoErr(t, store.CreateInsight(ctx, &memorydb.Insight{
		Agent:      "jarvis",
		Content:    "Fresh high-confidence insight",
		Category:   "workflow",
		Confidence: 0.9,
	}), "CreateInsight fresh")

	decayCount, err := countInsightDecayPreview(ctx, store, "jarvis", 30)
	must.NoErr(t, err, "countInsightDecayPreview")
	if decayCount != 1 {
		t.Fatalf("decay preview count = %d, want 1", decayCount)
	}

	gcCount, err := countInsightGCCandidates(ctx, store, "jarvis", 0.3)
	must.NoErr(t, err, "countInsightGCCandidates")
	if gcCount != 1 {
		t.Fatalf("gc preview count = %d, want 1", gcCount)
	}

	insights, err := store.ListInsights(ctx, "jarvis", 0)
	must.NoErr(t, err, "ListInsights")
	if len(insights) != 2 {
		t.Fatalf("preview helpers mutated insights; count = %d, want 2", len(insights))
	}
}
