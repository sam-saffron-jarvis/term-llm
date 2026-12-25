package tools

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

// TestHandoverPathsAlwaysAllowed ensures agents can maintain their handover
// plan file — which lives in term-llm's own data directory — without explicit
// read/write dir grants or approval prompts.
func TestHandoverPathsAlwaysAllowed(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)

	handoverDir := filepath.Join(xdg, "term-llm", "handover", "proj-abc123")
	must.NoErr(t, os.MkdirAll(handoverDir, 0o755), "MkdirAll")
	plan := filepath.Join(handoverDir, "2026-07-02-auth-refactor.md")

	perms := NewToolPermissions() // no read/write dirs granted

	allowed, err := perms.IsPathAllowedForWrite(plan)
	must.NoErr(t, err, "IsPathAllowedForWrite")
	if !allowed {
		t.Fatal("handover plan file should be writable without grants")
	}

	must.NoErr(t, os.WriteFile(plan, []byte("plan"), 0o644), "WriteFile")
	allowed, err = perms.IsPathAllowedForRead(plan)
	must.NoErr(t, err, "IsPathAllowedForRead")
	if !allowed {
		t.Fatal("handover plan file should be readable without grants")
	}

	// Other files in the data dir stay protected.
	other := filepath.Join(xdg, "term-llm", "sessions.db")
	allowed, err = perms.IsPathAllowedForWrite(other)
	must.NoErr(t, err, "IsPathAllowedForWrite other")
	if allowed {
		t.Fatal("non-handover data files must not be writable without grants")
	}
}
