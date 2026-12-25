package session

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func createWorkspaceTestSession(t *testing.T, store *SQLiteStore, id string) *Session {
	t.Helper()
	now := time.Now()
	sess := &Session{ID: id, Provider: "mock", ProviderKey: "mock", Model: "mock-model", Mode: ModeChat, Origin: OriginTUI, CreatedAt: now, UpdatedAt: now, Status: StatusActive}
	must.NoErr(t, store.Create(context.Background(), sess), "Create session")
	return sess
}

func TestWorkspaceGrantMigration46AndCRUDCascade(t *testing.T) {
	foundMigration := false
	for _, migration := range migrations {
		if migration.version == 46 {
			foundMigration = true
		}
	}
	if !foundMigration {
		t.Fatal("migration 46 missing")
	}

	store := newTestStore(t)
	ctx := context.Background()
	createWorkspaceTestSession(t, store, "workspace-session")
	now := time.Now().UTC().Truncate(time.Microsecond)
	grant := WorkspaceGrant{ID: "grant-1", Path: t.TempDir(), Access: WorkspaceAccessRead, Provenance: "guardian", Rationale: "reference", CreatedAt: now, UpdatedAt: now}
	must.NoErr(t, store.SaveWorkspaceGrant(ctx, "workspace-session", grant))
	grants, err := store.ListWorkspaceGrants(ctx, "workspace-session")
	if err != nil || len(grants) != 1 {
		t.Fatalf("ListWorkspaceGrants = %#v, %v", grants, err)
	}
	if grants[0].ID != grant.ID || grants[0].Path != grant.Path || grants[0].Access != WorkspaceAccessRead || grants[0].Provenance != "guardian" || grants[0].Rationale != "reference" {
		t.Fatalf("restored grant = %#v", grants[0])
	}

	grant.Access = WorkspaceAccessWrite
	grant.Rationale = "write elevation"
	grant.UpdatedAt = now.Add(time.Second)
	must.NoErr(t, store.SaveWorkspaceGrant(ctx, "workspace-session", grant))
	grants, err = store.ListWorkspaceGrants(ctx, "workspace-session")
	if err != nil || len(grants) != 1 || grants[0].Access != WorkspaceAccessWrite || grants[0].Rationale != "write elevation" {
		t.Fatalf("elevated grants = %#v, %v", grants, err)
	}

	must.NoErr(t, store.Delete(ctx, "workspace-session"))
	grants, err = store.ListWorkspaceGrants(ctx, "workspace-session")
	if err != nil || len(grants) != 0 {
		t.Fatalf("grants after session cascade = %#v, %v", grants, err)
	}
}

func TestMigration46UpgradesVersion45Database(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	store, err := NewSQLiteStore(Config{Enabled: true, Path: path})
	must.NoErr(t, err)
	must.NoErr(t, must.ErrOf(store.db.Exec("DROP TABLE session_workspace_grants")))
	must.NoErr(t, must.ErrOf(store.db.Exec("UPDATE schema_version SET version = 45")))
	must.NoErr(t, store.Close())

	upgraded := openTestStore(t, path)
	var version int
	must.NoErr(t, upgraded.db.QueryRow("SELECT version FROM schema_version").Scan(&version))
	if version != schemaVersion {
		t.Fatalf("schema version = %d, want %d", version, schemaVersion)
	}
	var table string
	must.NoErr(t, upgraded.db.QueryRow("SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'session_workspace_grants'").Scan(&table), "workspace grants table missing after migration")
}

func TestWorkspaceGrantDeleteAndBranchInheritance(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	sourceSession := createWorkspaceTestSession(t, store, "branch-source")
	primaryPath := t.TempDir()
	sourceSession.CWD = primaryPath
	must.NoErr(t, store.Update(ctx, sourceSession))
	now := time.Now()
	primary := WorkspaceGrant{ID: "primary", Path: primaryPath, Access: WorkspaceAccessWrite, Provenance: "human-confirmed-primary", Rationale: "direct human confirmation", CreatedAt: now, UpdatedAt: now}
	grant := WorkspaceGrant{ID: "stable-id", Path: t.TempDir(), Access: WorkspaceAccessRead, Provenance: "guardian", Rationale: "compare source", CreatedAt: now.Add(time.Millisecond), UpdatedAt: now.Add(time.Millisecond)}
	legacyYolo := WorkspaceGrant{ID: "legacy-yolo", Path: t.TempDir(), Access: WorkspaceAccessWrite, Provenance: "yolo", Rationale: "legacy bug", CreatedAt: now.Add(2 * time.Millisecond), UpdatedAt: now.Add(2 * time.Millisecond)}
	for _, workspaceGrant := range []WorkspaceGrant{primary, grant, legacyYolo} {
		must.NoErr(t, store.SaveWorkspaceGrant(ctx, "branch-source", workspaceGrant))
	}

	branch, err := store.CreateBranch(ctx, "branch-source", CreateBranchOptions{AnchorMessageID: 0})
	must.NoErr(t, err)
	copied, err := store.ListWorkspaceGrants(ctx, branch.Session.ID)
	if err != nil || len(copied) != 2 {
		t.Fatalf("branch grants = %#v, %v", copied, err)
	}
	byID := make(map[string]WorkspaceGrant, len(copied))
	for _, copiedGrant := range copied {
		byID[copiedGrant.ID] = copiedGrant
	}
	if _, copiedYolo := byID[legacyYolo.ID]; copiedYolo {
		t.Fatalf("branch copied legacy yolo authority: %#v", copied)
	}
	if byID[primary.ID].Path != primary.Path || byID[primary.ID].Provenance != primary.Provenance || byID[grant.ID].Path != grant.Path {
		t.Fatalf("branch grants = %#v, want matching primary confirmation and additional grant", copied)
	}
	if branch.Session.CWD != primaryPath {
		t.Fatalf("branch CWD = %q, want primary path %q", branch.Session.CWD, primaryPath)
	}

	must.NoErr(t, store.DeleteWorkspaceGrant(ctx, branch.Session.ID, grant.ID))
	if err := store.DeleteWorkspaceGrant(ctx, branch.Session.ID, grant.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete = %v, want ErrNotFound", err)
	}
	branchGrants, err := store.ListWorkspaceGrants(ctx, branch.Session.ID)
	if err != nil || len(branchGrants) != 1 || branchGrants[0].ID != primary.ID {
		t.Fatalf("branch primary after additional revoke = %#v, %v", branchGrants, err)
	}
	source, err := store.ListWorkspaceGrants(ctx, "branch-source")
	if err != nil || len(source) != 3 {
		t.Fatalf("source grants changed with branch revoke: %#v, %v", source, err)
	}
}
