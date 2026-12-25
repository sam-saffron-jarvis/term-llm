package session

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestSQLiteStorePersistsWorktreeDir(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	worktreeDir := filepath.Join(t.TempDir(), "repo-wt")
	sess := &Session{
		ID:          "sess_worktree",
		Provider:    "mock",
		Model:       "tiny",
		Mode:        ModeChat,
		CWD:         worktreeDir,
		WorktreeDir: worktreeDir,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
		Status:      StatusActive,
	}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	got, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get")
	if got.WorktreeDir != worktreeDir {
		t.Fatalf("Get WorktreeDir = %q, want %q", got.WorktreeDir, worktreeDir)
	}

	updatedDir := filepath.Join(t.TempDir(), "repo-wt-2")
	got.WorktreeDir = updatedDir
	got.CWD = updatedDir
	must.NoErr(t, store.Update(ctx, got), "Update")

	got, err = store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get after update")
	if got.WorktreeDir != updatedDir {
		t.Fatalf("updated WorktreeDir = %q, want %q", got.WorktreeDir, updatedDir)
	}

	list, err := store.List(ctx, ListOptions{Limit: 10})
	must.NoErr(t, err, "List")
	if len(list) != 1 {
		t.Fatalf("List len = %d, want 1", len(list))
	}
	if list[0].WorktreeDir != updatedDir {
		t.Fatalf("summary WorktreeDir = %q, want %q", list[0].WorktreeDir, updatedDir)
	}
}
