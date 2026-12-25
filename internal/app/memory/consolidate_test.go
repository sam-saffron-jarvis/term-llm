package memory

import (
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestMemoryConsolidateApplyModeDefaultsToDryRun(t *testing.T) {
	apply, err := memoryConsolidateApplyMode(false, false)
	must.NoErr(t, err, "memoryConsolidateApplyMode default error")
	if apply {
		t.Fatal("memoryConsolidateApplyMode default returned apply=true, want dry-run")
	}
}

func TestMemoryConsolidateApplyModeRequiresNoDryRunConflict(t *testing.T) {
	apply, err := memoryConsolidateApplyMode(false, true)
	must.NoErr(t, err, "memoryConsolidateApplyMode apply error")
	if !apply {
		t.Fatal("memoryConsolidateApplyMode apply returned false")
	}

	if _, err := memoryConsolidateApplyMode(true, true); err == nil {
		t.Fatal("memoryConsolidateApplyMode with --dry-run and --apply expected error")
	}
}
