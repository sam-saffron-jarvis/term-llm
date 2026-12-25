package project

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
)

func TestAssignSessionForDirAndReconcileHistory(t *testing.T) {
	store := sessiontest.New(t)
	ctx := context.Background()
	root := t.TempDir()
	p := &session.Project{Name: "Automatic", CanonicalDir: root}
	must.NoErr(t, store.CreateProject(ctx, p))
	now := time.Now()
	legacy := &session.Session{ID: "legacy-auto-project", Provider: "mock", Model: "mock", CWD: root, CreatedAt: now, UpdatedAt: now}
	must.NoErr(t, store.Create(ctx, legacy))
	fresh := &session.Session{ID: "fresh-auto-project", CWD: root}
	matched, err := AssignSessionForDir(ctx, store, fresh, root)
	if err != nil || matched == nil || fresh.ProjectID != p.ID || fresh.ProjectName != p.Name {
		t.Fatalf("fresh assignment = project %#v session %#v, %v", matched, fresh, err)
	}

	claimed, err := ReconcileAll(ctx, store)
	if err != nil || claimed != 1 {
		t.Fatalf("first reconciliation = %d, %v; want 1", claimed, err)
	}
	claimed, err = ReconcileAll(ctx, store)
	if err != nil || claimed != 0 {
		t.Fatalf("second reconciliation = %d, %v; want 0", claimed, err)
	}
	persisted, err := store.Get(ctx, legacy.ID)
	if err != nil || persisted.ProjectID != p.ID {
		t.Fatalf("legacy session = %#v, %v", persisted, err)
	}
}

func TestReconcileAllSkipsUnavailableProject(t *testing.T) {
	store := sessiontest.New(t)
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "project")
	must.NoErr(t, os.Mkdir(root, 0o755))
	p := &session.Project{Name: "Unavailable", CanonicalDir: root}
	must.NoErr(t, store.CreateProject(ctx, p))
	must.NoErr(t, os.RemoveAll(root))
	claimed, err := ReconcileAll(ctx, store)
	if err != nil || claimed != 0 {
		t.Fatalf("unavailable reconciliation = %d, %v", claimed, err)
	}
}

func TestAssignSessionForDirSkipsArchivedProject(t *testing.T) {
	store := sessiontest.New(t)
	ctx := context.Background()
	root := t.TempDir()
	p := &session.Project{Name: "Archived", CanonicalDir: root}
	must.NoErr(t, store.CreateProject(ctx, p))
	archived := true
	must.NoErr(t, must.ErrOf(store.UpdateProject(ctx, p.ID, session.ProjectUpdate{Archived: &archived})))
	sess := &session.Session{CWD: root}
	matched, err := AssignSessionForDir(ctx, store, sess, root)
	if err != nil || matched != nil || sess.ProjectID != "" {
		t.Fatalf("archived assignment = project %#v session %#v, %v", matched, sess, err)
	}
}
