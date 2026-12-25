package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestProjectMigrationsAndCRUDStableIdentity(t *testing.T) {
	found47, found48 := false, false
	for _, migration := range migrations {
		found47 = found47 || migration.version == projectSchemaVersion
		found48 = found48 || migration.version == 48
	}
	if !found47 || !found48 {
		t.Fatalf("project migrations present = 47:%t 48:%t", found47, found48)
	}
	store := openTestStore(t, ":memory:")
	ctx := context.Background()
	p := &Project{Name: "Alpha", CanonicalDir: filepath.Join(t.TempDir(), "alpha")}
	must.NoErr(t, store.CreateProject(ctx, p))
	if len(p.ID) <= len("prj_") || p.ID[:4] != "prj_" {
		t.Fatalf("project ID = %q", p.ID)
	}
	duplicate := &Project{Name: "Duplicate", CanonicalDir: p.CanonicalDir}
	if err := store.CreateProject(ctx, duplicate); !errors.Is(err, ErrProjectDuplicate) {
		t.Fatalf("duplicate error = %v", err)
	}
	if duplicate.ID != p.ID {
		t.Fatalf("duplicate ID = %q, want %q", duplicate.ID, p.ID)
	}
	archive := true
	must.NoErr(t, must.ErrOf(store.UpdateProject(ctx, p.ID, ProjectUpdate{Archived: &archive})))
	restored := &Project{Name: "Restored", CanonicalDir: p.CanonicalDir}
	must.NoErr(t, store.CreateProject(ctx, restored))
	if restored.ID != p.ID || restored.Archived() {
		t.Fatalf("restored project = %#v", restored)
	}
	list, err := store.ListProjects(ctx, ProjectListOptions{})
	if err != nil || len(list) != 1 || list[0].Name != "Restored" {
		t.Fatalf("projects = %#v, %v", list, err)
	}
}

func openProjectMigration46DB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	must.NoErr(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	seedProjectMigration46Schema(t, db)
	return db
}

func seedProjectMigration46Schema(t *testing.T, db *sql.DB) {
	t.Helper()
	preProjectSchema := strings.Replace(schema, "    project_id TEXT,\n", "", 1)
	if preProjectSchema == schema {
		t.Fatal("project_id column not found in current schema")
	}
	// Version 46 also predates the v60 pinned rank.
	prePinOrderSchema := strings.Replace(preProjectSchema, "    pin_order INTEGER,\n", "", 1)
	if prePinOrderSchema == preProjectSchema {
		t.Fatal("pin_order column not found in current schema")
	}
	preProjectSchema = prePinOrderSchema
	must.NoErr(t, must.ErrOf(db.Exec(preProjectSchema)), "seed pre-project schema")
	must.NoErr(t, must.ErrOf(db.Exec(`
		CREATE TABLE schema_version (version INTEGER NOT NULL);
		INSERT INTO schema_version(version) VALUES (46);
		INSERT INTO sessions (id, provider, model) VALUES ('legacy-project-migration', 'mock', 'mock');
	`)), "seed schema version")
}

func TestProjectMigration47UpgradesExistingDatabase(t *testing.T) {
	db := openProjectMigration46DB(t)
	must.NoErr(t, initSchema(db), "initSchema")

	var version int
	must.NoErr(t, db.QueryRow("SELECT version FROM schema_version").Scan(&version))
	if version != schemaVersion {
		t.Fatalf("schema version = %d, want %d", version, schemaVersion)
	}
	var projectID sql.NullString
	must.NoErr(t, db.QueryRow("SELECT project_id FROM sessions WHERE id = 'legacy-project-migration'").Scan(&projectID), "read migrated session")
	if projectID.Valid {
		t.Fatalf("legacy session project_id = %q, want NULL", projectID.String)
	}
	var projectsTable int
	must.NoErr(t, db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'projects'").Scan(&projectsTable))
	if projectsTable != 1 {
		t.Fatalf("projects table count = %d, want 1", projectsTable)
	}
}

func TestProjectMigration48RepairsVersion47WithoutProjectColumn(t *testing.T) {
	db := openProjectMigration46DB(t)
	must.NoErr(t, must.ErrOf(db.Exec("UPDATE schema_version SET version = ?", projectSchemaVersion)))

	must.NoErr(t, initSchema(db), "initSchema")

	var version int
	must.NoErr(t, db.QueryRow("SELECT version FROM schema_version").Scan(&version))
	if version != schemaVersion {
		t.Fatalf("schema version = %d, want %d", version, schemaVersion)
	}
	var projectID sql.NullString
	must.NoErr(t, db.QueryRow("SELECT project_id FROM sessions WHERE id = 'legacy-project-migration'").Scan(&projectID), "read repaired session")
	if projectID.Valid {
		t.Fatalf("legacy session project_id = %q, want NULL", projectID.String)
	}
	var projectsTable int
	must.NoErr(t, db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'projects'").Scan(&projectsTable))
	if projectsTable != 1 {
		t.Fatalf("projects table count = %d, want 1", projectsTable)
	}
}

func TestProjectMigration47FailureLeavesNoPartialSchema(t *testing.T) {
	db := openProjectMigration46DB(t)
	originalMigrations := migrations
	migrations = append([]migration(nil), originalMigrations...)
	for i := range migrations {
		if migrations[i].version != projectSchemaVersion {
			continue
		}
		migrations[i].description = "injected project migration failure"
		migrations[i].up = func(db schemaExecutor) error {
			if _, err := db.Exec("ALTER TABLE sessions ADD COLUMN project_id TEXT"); err != nil {
				return err
			}
			if _, err := db.Exec(projectsSchemaV47); err != nil {
				return err
			}
			return errors.New("injected failure")
		}
		break
	}
	t.Cleanup(func() { migrations = originalMigrations })

	if err := initSchema(db); err == nil {
		t.Fatal("initSchema succeeded; want injected migration failure")
	}
	var version int
	must.NoErr(t, db.QueryRow("SELECT version FROM schema_version").Scan(&version))
	if version != 46 {
		t.Fatalf("schema version = %d, want 46", version)
	}
	var projectsTable int
	must.NoErr(t, db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'projects'").Scan(&projectsTable))
	if projectsTable != 0 {
		t.Fatal("failed migration left projects table behind")
	}
	rows, err := db.Query("PRAGMA table_info(sessions)")
	must.NoErr(t, err)
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		must.NoErr(t, rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey))
		if name == "project_id" {
			t.Fatal("failed migration left project_id column behind")
		}
	}
	must.NoErr(t, rows.Err())
}

func TestConcurrentDuplicateProjectCreateKeepsOneIdentity(t *testing.T) {
	store := openTestStore(t, ":memory:")
	ctx := context.Background()
	dir := t.TempDir()
	start := make(chan struct{})
	projects := []*Project{{Name: "One", CanonicalDir: dir}, {Name: "Two", CanonicalDir: dir}}
	errs := make(chan error, 2)
	for _, project := range projects {
		project := project
		go func() { <-start; errs <- store.CreateProject(ctx, project) }()
	}
	close(start)
	err1, err2 := <-errs, <-errs
	if !((err1 == nil && errors.Is(err2, ErrProjectDuplicate)) || (err2 == nil && errors.Is(err1, ErrProjectDuplicate))) {
		t.Fatalf("create errors = %v, %v", err1, err2)
	}
	if projects[0].ID == "" || projects[0].ID != projects[1].ID {
		t.Fatalf("project IDs = %q, %q", projects[0].ID, projects[1].ID)
	}
	list, err := store.ListProjects(ctx, ProjectListOptions{IncludeArchived: true})
	if err != nil || len(list) != 1 {
		t.Fatalf("projects = %#v, %v", list, err)
	}
}

func TestSessionProjectRoundTripSearchAndConditionalBinding(t *testing.T) {
	store := openTestStore(t, ":memory:")
	ctx := context.Background()
	p := &Project{Name: "Alpha", CanonicalDir: t.TempDir()}
	must.NoErr(t, store.CreateProject(ctx, p))
	sess := createWorkspaceTestSession(t, store, "project-session")
	binding := SessionWorkspaceBinding{ProjectID: p.ID, CWD: p.CanonicalDir}
	bound, err := store.BindSessionWorkspace(ctx, sess.ID, binding)
	must.NoErr(t, err)
	if bound.ProjectID != p.ID || bound.CWD != p.CanonicalDir || bound.ProjectName != p.Name {
		t.Fatalf("bound session = %#v", bound)
	}
	must.NoErr(t, must.ErrOf(store.BindSessionWorkspace(ctx, sess.ID, binding)), "idempotent bind")
	if _, err := store.BindSessionWorkspace(ctx, sess.ID, SessionWorkspaceBinding{ProjectID: "prj_other", CWD: t.TempDir()}); !errors.Is(err, ErrWorkspaceConflict) {
		t.Fatalf("conflicting bind = %v", err)
	}
	msg := NewMessage(sess.ID, core.UserText("project needle"), 0)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, msg))
	listed, err := store.List(ctx, ListOptions{ProjectID: p.ID})
	if err != nil || len(listed) != 1 || listed[0].ProjectID != p.ID || listed[0].ProjectName != p.Name {
		t.Fatalf("listed = %#v, %v", listed, err)
	}
	searched, err := store.Search(ctx, SearchOptions{Query: "project needle", ProjectID: p.ID})
	if err != nil || len(searched) != 1 || searched[0].ProjectID != p.ID || searched[0].ProjectName != p.Name {
		t.Fatalf("searched = %#v, %v", searched, err)
	}
	legacy := &Session{ID: "legacy-assignment", Provider: "mock", Model: "mock", CWD: p.CanonicalDir, CreatedAt: time.Now(), UpdatedAt: time.Now(), Status: StatusComplete}
	must.NoErr(t, store.Create(ctx, legacy))
	must.NoErr(t, store.AssignSessionProject(ctx, legacy.ID, p.ID, legacy.CWD, legacy.WorktreeDir))
	assigned, err := store.Get(ctx, legacy.ID)
	if err != nil || assigned.ProjectID != p.ID || assigned.CWD != p.CanonicalDir || assigned.WorktreeDir != "" {
		t.Fatalf("assigned session = %#v, %v", assigned, err)
	}
	if err := store.AssignSessionProject(ctx, legacy.ID, "prj_other", legacy.CWD, legacy.WorktreeDir); !errors.Is(err, ErrWorkspaceConflict) {
		t.Fatalf("second assignment = %v", err)
	}
	moved := &Session{ID: "assignment-moved", Provider: "mock", Model: "mock", CWD: p.CanonicalDir, CreatedAt: time.Now(), UpdatedAt: time.Now(), Status: StatusComplete}
	must.NoErr(t, store.Create(ctx, moved))
	expectedCWD := moved.CWD
	moved.CWD = t.TempDir()
	must.NoErr(t, store.Update(ctx, moved))
	if err := store.AssignSessionProject(ctx, moved.ID, p.ID, expectedCWD, ""); !errors.Is(err, ErrWorkspaceConflict) {
		t.Fatalf("assignment after workspace change = %v", err)
	}
	unchanged, err := store.Get(ctx, moved.ID)
	if err != nil || unchanged.ProjectID != "" {
		t.Fatalf("raced assignment changed project: %#v, %v", unchanged, err)
	}
}

func TestSwitchSessionWorkspaceExplicitlyMovesProjectSession(t *testing.T) {
	store := openTestStore(t, ":memory:")
	ctx := context.Background()
	project := &Project{Name: "Switchable", CanonicalDir: t.TempDir()}
	must.NoErr(t, store.CreateProject(ctx, project))
	sess := createWorkspaceTestSession(t, store, "switch-workspace")
	first := filepath.Join(project.CanonicalDir, "first")
	must.NoErr(t, must.ErrOf(store.BindSessionWorkspace(ctx, sess.ID, SessionWorkspaceBinding{ProjectID: project.ID, CWD: first, WorktreeDir: first})))
	second := filepath.Join(project.CanonicalDir, "second")
	moved, err := store.SwitchSessionWorkspace(ctx, sess.ID, SessionWorkspaceBinding{ProjectID: project.ID, CWD: second, WorktreeDir: second})
	must.NoErr(t, err)
	if moved.CWD != second || moved.WorktreeDir != second || moved.ProjectID != project.ID {
		t.Fatalf("switched session = %#v", moved)
	}
	if _, err := store.SwitchSessionWorkspace(ctx, sess.ID, SessionWorkspaceBinding{ProjectID: "prj_other", CWD: project.CanonicalDir}); !errors.Is(err, ErrWorkspaceConflict) {
		t.Fatalf("cross-project switch error = %v", err)
	}
}

func TestStaleSessionUpdateCannotOverwriteProjectWorkspaceBinding(t *testing.T) {
	store := openTestStore(t, ":memory:")
	ctx := context.Background()
	project := &Project{Name: "Immutable", CanonicalDir: t.TempDir()}
	must.NoErr(t, store.CreateProject(ctx, project))
	stale := createWorkspaceTestSession(t, store, "stale-metadata-update")
	binding := SessionWorkspaceBinding{ProjectID: project.ID, CWD: project.CanonicalDir, WorktreeDir: filepath.Join(project.CanonicalDir, "managed")}
	must.NoErr(t, must.ErrOf(store.BindSessionWorkspace(ctx, stale.ID, binding)))
	stale.Name = "metadata update after binding"
	stale.CWD = ""
	stale.WorktreeDir = ""
	must.NoErr(t, store.Update(ctx, stale))
	persisted, err := store.Get(ctx, stale.ID)
	must.NoErr(t, err)
	if persisted.ProjectID != project.ID || persisted.CWD != binding.CWD || persisted.WorktreeDir != binding.WorktreeDir || persisted.Name != stale.Name {
		t.Fatalf("stale update changed immutable binding: %#v", persisted)
	}
}

func TestConcurrentWorkspaceBindingFirstWriterWins(t *testing.T) {
	store := openTestStore(t, ":memory:")
	ctx := context.Background()
	sess := createWorkspaceTestSession(t, store, "binding-race")
	start := make(chan struct{})
	type result struct {
		project string
		err     error
	}
	results := make(chan result, 2)
	for _, project := range []string{"prj_a", "prj_b"} {
		project := project
		go func() {
			<-start
			_, err := store.BindSessionWorkspace(ctx, sess.ID, SessionWorkspaceBinding{ProjectID: project, CWD: "/tmp/" + project})
			results <- result{project: project, err: err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	successes, conflicts := 0, 0
	winner := ""
	for _, got := range []result{first, second} {
		switch {
		case got.err == nil:
			successes++
			winner = got.project
		case errors.Is(got.err, ErrWorkspaceConflict):
			conflicts++
		default:
			t.Fatalf("binding %s error = %v", got.project, got.err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("successes=%d conflicts=%d", successes, conflicts)
	}
	persisted, err := store.Get(ctx, sess.ID)
	if err != nil || persisted.ProjectID != winner || persisted.CWD != "/tmp/"+winner {
		t.Fatalf("winner=%q persisted=%#v err=%v", winner, persisted, err)
	}
}

func TestProjectSidebarActivityUsesAllRowsBeyondPinnedWindow(t *testing.T) {
	store := openTestStore(t, ":memory:")
	ctx := context.Background()
	alpha := &Project{Name: "Alpha", CanonicalDir: filepath.Join(t.TempDir(), "alpha")}
	beta := &Project{Name: "Beta", CanonicalDir: filepath.Join(t.TempDir(), "beta")}
	for _, project := range []*Project{alpha, beta} {
		must.NoErr(t, store.CreateProject(ctx, project))
	}
	old := time.Now().Add(-24 * time.Hour)
	for i := 0; i < 4; i++ {
		sess := createWorkspaceTestSession(t, store, fmt.Sprintf("alpha-pinned-%d", i))
		must.NoErr(t, must.ErrOf(store.BindSessionWorkspace(ctx, sess.ID, SessionWorkspaceBinding{ProjectID: alpha.ID, CWD: alpha.CanonicalDir})))
		must.NoErr(t, must.ErrOf(store.SetSessionPinned(ctx, sess.ID, true)))
		message := NewMessage(sess.ID, core.UserText("old pinned"), 0)
		message.CreatedAt = old.Add(time.Duration(i) * time.Minute)
		must.NoErr(t, store.AddMessage(ctx, sess.ID, message))
	}
	latest := createWorkspaceTestSession(t, store, "alpha-latest-unpinned")
	must.NoErr(t, must.ErrOf(store.BindSessionWorkspace(ctx, latest.ID, SessionWorkspaceBinding{ProjectID: alpha.ID, CWD: alpha.CanonicalDir})))
	latestMessage := NewMessage(latest.ID, core.UserText("latest unpinned"), 0)
	latestMessage.CreatedAt = time.Now()
	must.NoErr(t, store.AddMessage(ctx, latest.ID, latestMessage))
	betaSession := createWorkspaceTestSession(t, store, "beta-middle")
	must.NoErr(t, must.ErrOf(store.BindSessionWorkspace(ctx, betaSession.ID, SessionWorkspaceBinding{ProjectID: beta.ID, CWD: beta.CanonicalDir})))
	betaMessage := NewMessage(betaSession.ID, core.UserText("middle"), 0)
	betaMessage.CreatedAt = time.Now().Add(-time.Hour)
	must.NoErr(t, store.AddMessage(ctx, betaSession.ID, betaMessage))

	groups, err := store.Sidebar(ctx, SidebarOptions{PerProject: 2, IncludeArchivedProjects: true})
	must.NoErr(t, err)
	// Groups list in their persisted rank; each still reports its latest
	// activity, including rows beyond the pinned window.
	activity := map[string]time.Time{}
	for _, group := range groups {
		if group.Project != nil {
			activity[group.Project.ID] = group.LastActivity
		}
	}
	if !activity[alpha.ID].After(activity[beta.ID]) || !activity[alpha.ID].Equal(latestMessage.CreatedAt) {
		t.Fatalf("group activity alpha=%v beta=%v latest=%v", activity[alpha.ID], activity[beta.ID], latestMessage.CreatedAt)
	}
}

func TestProjectSidebarBoundedGroupsAndIndependentCursor(t *testing.T) {
	store := openTestStore(t, ":memory:")
	ctx := context.Background()
	alpha := &Project{Name: "Alpha", CanonicalDir: filepath.Join(t.TempDir(), "alpha")}
	beta := &Project{Name: "Beta", CanonicalDir: filepath.Join(t.TempDir(), "beta")}
	for _, p := range []*Project{alpha, beta} {
		must.NoErr(t, store.CreateProject(ctx, p))
	}
	for i := 0; i < 4; i++ {
		s := createWorkspaceTestSession(t, store, fmt.Sprintf("alpha-%d", i))
		must.NoErr(t, must.ErrOf(store.BindSessionWorkspace(ctx, s.ID, SessionWorkspaceBinding{ProjectID: alpha.ID, CWD: alpha.CanonicalDir})))
		msg := NewMessage(s.ID, core.UserText(fmt.Sprintf("turn %d", i)), 0)
		msg.CreatedAt = time.Now().Add(time.Duration(i) * time.Second)
		must.NoErr(t, store.AddMessage(ctx, s.ID, msg))
	}
	spawnChild := createWorkspaceTestSession(t, store, "spawn-child")
	spawnChild.ParentID = "alpha-0"
	spawnChild.IsSubagent = true
	must.NoErr(t, store.Update(ctx, spawnChild))
	must.NoErr(t, must.ErrOf(store.BindSessionWorkspace(ctx, spawnChild.ID, SessionWorkspaceBinding{ProjectID: alpha.ID, CWD: alpha.CanonicalDir})))
	spawnMessage := NewMessage(spawnChild.ID, core.UserText("internal delegated review"), 0)
	spawnMessage.CreatedAt = time.Now().Add(time.Hour)
	must.NoErr(t, store.AddMessage(ctx, spawnChild.ID, spawnMessage))
	if matches, err := store.Search(ctx, SearchOptions{Query: "internal delegated review", ExcludeSubagents: true}); err != nil || len(matches) != 0 {
		t.Fatalf("spawn_agent child leaked into sidebar search: %#v, %v", matches, err)
	}
	if summaries, err := store.List(ctx, ListOptions{Limit: 100, ExcludeSubagents: true}); err != nil {
		t.Fatal(err)
	} else {
		for _, summary := range summaries {
			if summary.ID == spawnChild.ID {
				t.Fatalf("spawn_agent child leaked into flat sidebar list: %#v", summaries)
			}
		}
	}
	createWorkspaceTestSession(t, store, "legacy-null")
	groups, err := store.Sidebar(ctx, SidebarOptions{PerProject: 2})
	must.NoErr(t, err)
	var alphaGroup, betaGroup, nullGroup *SidebarGroup
	for i := range groups {
		group := &groups[i]
		switch {
		case group.Project != nil && group.Project.ID == alpha.ID:
			alphaGroup = group
		case group.Project != nil && group.Project.ID == beta.ID:
			betaGroup = group
		case group.NoProject:
			nullGroup = group
		}
	}
	if alphaGroup == nil || len(alphaGroup.Sessions) != 2 || alphaGroup.SessionCount != 4 || alphaGroup.NextCursor == "" {
		t.Fatalf("alpha group = %#v", alphaGroup)
	}
	for _, summary := range alphaGroup.Sessions {
		if summary.ID == spawnChild.ID {
			t.Fatalf("spawn_agent child leaked into project sidebar: %#v", alphaGroup)
		}
	}
	if betaGroup == nil || len(betaGroup.Sessions) != 0 {
		t.Fatalf("empty beta group = %#v", betaGroup)
	}
	if nullGroup == nil || nullGroup.SessionCount != 1 {
		t.Fatalf("null group = %#v", nullGroup)
	}
	cursor, _ := DecodeProjectSessionCursor(alphaGroup.NextCursor)
	// A newer row arriving before the cursor must not shift the second page or
	// duplicate a row from the first page.
	newest := createWorkspaceTestSession(t, store, "alpha-newest")
	must.NoErr(t, must.ErrOf(store.BindSessionWorkspace(ctx, newest.ID, SessionWorkspaceBinding{ProjectID: alpha.ID, CWD: alpha.CanonicalDir})))
	newestMessage := NewMessage(newest.ID, core.UserText("new after first page"), 0)
	newestMessage.CreatedAt = time.Now().Add(time.Hour)
	must.NoErr(t, store.AddMessage(ctx, newest.ID, newestMessage))
	page, err := store.List(ctx, ListOptions{ProjectID: alpha.ID, ProjectCursor: &cursor, Limit: 2, SortByActivity: true, ExcludeSubagents: true})
	if err != nil || len(page) != 2 {
		all, _ := store.List(ctx, ListOptions{ProjectID: alpha.ID, Limit: 10, SortByActivity: true})
		t.Fatalf("second page = %#v, %v; cursor=%#v all=%#v", page, err, cursor, all)
	}
	seen := map[string]bool{}
	for _, summary := range alphaGroup.Sessions {
		seen[summary.ID] = true
	}
	for _, summary := range page {
		if seen[summary.ID] {
			t.Fatalf("duplicate cursor row %s", summary.ID)
		}
	}
}

func TestProjectSidebarCountsRespectArchivedSessionFilter(t *testing.T) {
	store := openTestStore(t, ":memory:")
	ctx := context.Background()
	project := &Project{Name: "Archived conversations", CanonicalDir: t.TempDir()}
	must.NoErr(t, store.CreateProject(ctx, project))
	sess := createWorkspaceTestSession(t, store, "archived-project-session")
	must.NoErr(t, must.ErrOf(store.BindSessionWorkspace(ctx, sess.ID, SessionWorkspaceBinding{ProjectID: project.ID, CWD: project.CanonicalDir})))
	sess.Archived = true
	must.NoErr(t, store.Update(ctx, sess))
	groups, err := store.Sidebar(ctx, SidebarOptions{PerProject: 2})
	must.NoErr(t, err)
	if len(groups) != 1 || groups[0].SessionCount != 0 || len(groups[0].Sessions) != 0 {
		t.Fatalf("filtered sidebar groups = %#v", groups)
	}
	groups, err = store.Sidebar(ctx, SidebarOptions{PerProject: 2, IncludeArchivedSessions: true})
	must.NoErr(t, err)
	if len(groups) != 1 || groups[0].SessionCount != 1 || len(groups[0].Sessions) != 1 {
		t.Fatalf("archived-inclusive sidebar groups = %#v", groups)
	}
}

func TestClaimProjectSessionsIsIdempotentAndSnapshotGuarded(t *testing.T) {
	store := openTestStore(t, ":memory:")
	ctx := context.Background()
	project := &Project{Name: "Claim", CanonicalDir: t.TempDir()}
	must.NoErr(t, store.CreateProject(ctx, project))
	matching := createWorkspaceTestSession(t, store, "claim-matching")
	moved := createWorkspaceTestSession(t, store, "claim-moved")
	staleMoved := ProjectSessionMatch{ID: moved.ID, CWD: moved.CWD, WorktreeDir: moved.WorktreeDir}
	moved.CWD = t.TempDir()
	must.NoErr(t, store.Update(ctx, moved))

	claimed, err := store.ClaimProjectSessions(ctx, project.ID, []ProjectSessionMatch{
		{ID: matching.ID, CWD: matching.CWD, WorktreeDir: matching.WorktreeDir},
		staleMoved,
	})
	if err != nil || claimed != 1 {
		t.Fatalf("first claim = %d, %v; want 1", claimed, err)
	}
	claimed, err = store.ClaimProjectSessions(ctx, project.ID, []ProjectSessionMatch{{ID: matching.ID, CWD: matching.CWD, WorktreeDir: matching.WorktreeDir}})
	if err != nil || claimed != 0 {
		t.Fatalf("second claim = %d, %v; want 0", claimed, err)
	}
	loadedMatching, _ := store.Get(ctx, matching.ID)
	loadedMoved, _ := store.Get(ctx, moved.ID)
	if loadedMatching.ProjectID != project.ID || loadedMoved.ProjectID != "" {
		t.Fatalf("claimed sessions = matching %#v, moved %#v", loadedMatching, loadedMoved)
	}
}

func TestBootstrapProjectIsAtomicAndIdempotent(t *testing.T) {
	store := openTestStore(t, ":memory:")
	ctx := context.Background()
	legacy := createWorkspaceTestSession(t, store, "legacy-bootstrap")
	p := &Project{Name: "Bootstrap", CanonicalDir: t.TempDir()}
	must.NoErr(t, store.BootstrapProject(ctx, p, []ProjectSessionMatch{{ID: legacy.ID, CWD: legacy.CWD, WorktreeDir: legacy.WorktreeDir}}))
	firstID := p.ID
	loaded, err := store.Get(ctx, legacy.ID)
	if err != nil || loaded.ProjectID != firstID {
		t.Fatalf("backfilled session = %#v, %v", loaded, err)
	}
	repeated := &Project{Name: "Other", CanonicalDir: t.TempDir()}
	must.NoErr(t, store.BootstrapProject(ctx, repeated, nil))
	if repeated.ID != firstID {
		t.Fatalf("repeated bootstrap ID = %q, want %q", repeated.ID, firstID)
	}
	projects, err := store.ListProjects(ctx, ProjectListOptions{IncludeArchived: true})
	if err != nil || len(projects) != 1 {
		t.Fatalf("projects = %#v, %v", projects, err)
	}
}

func TestBootstrapProjectSkipsSessionWhoseWorkspaceChanged(t *testing.T) {
	store := openTestStore(t, ":memory:")
	ctx := context.Background()
	legacy := createWorkspaceTestSession(t, store, "bootstrap-workspace-race")
	legacy.CWD = t.TempDir()
	must.NoErr(t, store.Update(ctx, legacy))
	match := ProjectSessionMatch{ID: legacy.ID, CWD: legacy.CWD, WorktreeDir: legacy.WorktreeDir}
	legacy.CWD = t.TempDir()
	must.NoErr(t, store.Update(ctx, legacy))

	project := &Project{Name: "Bootstrap", CanonicalDir: match.CWD}
	must.NoErr(t, store.BootstrapProject(ctx, project, []ProjectSessionMatch{match}))
	loaded, err := store.Get(ctx, legacy.ID)
	must.NoErr(t, err)
	if loaded.ProjectID != "" {
		t.Fatalf("changed workspace was claimed by bootstrap project: %#v", loaded)
	}
}
