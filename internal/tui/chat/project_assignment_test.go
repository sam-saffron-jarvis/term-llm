package chat

import (
	"context"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
)

func TestPersistNewTUISessionAssignsRegisteredProject(t *testing.T) {
	store := sessiontest.New(t)
	ctx := context.Background()
	root := t.TempDir()
	p := &session.Project{Name: "TUI project", CanonicalDir: root}
	must.NoErr(t, store.CreateProject(ctx, p))
	// Keep this focused on assignment rather than the asynchronous history repair.
	reconciledTUIProjects.Store(p.ID, struct{}{})
	defer reconciledTUIProjects.Delete(p.ID)

	now := time.Now()
	sess := &session.Session{ID: session.NewID(), Provider: "mock", Model: "mock", Mode: session.ModeChat, Origin: session.OriginTUI, CWD: root, CreatedAt: now, UpdatedAt: now}
	persistNewTUISession(ctx, store, sess)
	persisted, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err)
	if persisted.ProjectID != p.ID || persisted.ProjectName != p.Name {
		t.Fatalf("persisted project = %q %q, want %q %q", persisted.ProjectID, persisted.ProjectName, p.ID, p.Name)
	}
}

func TestPersistNewTUISessionLeavesUnregisteredDirectoryUnassigned(t *testing.T) {
	store := sessiontest.New(t)
	now := time.Now()
	sess := &session.Session{ID: session.NewID(), Provider: "mock", Model: "mock", CWD: t.TempDir(), CreatedAt: now, UpdatedAt: now}
	persistNewTUISession(context.Background(), store, sess)
	persisted, err := store.Get(context.Background(), sess.ID)
	must.NoErr(t, err)
	if persisted.ProjectID != "" {
		t.Fatalf("unexpected project assignment: %#v", persisted)
	}
}
