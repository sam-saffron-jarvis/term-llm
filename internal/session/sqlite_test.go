package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestPromptHistoryCrossSessionTraversal(t *testing.T) {
	store, err := NewStore(Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	must.NoErr(t, err, "NewStore")
	defer store.Close()
	ctx := context.Background()

	sessA := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat, Agent: "jarvis"}
	must.NoErr(t, store.Create(ctx, sessA), "Create sessA")
	sessB := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat, Agent: "jarvis"}
	must.NoErr(t, store.Create(ctx, sessB), "Create sessB")
	sessBlankAgent := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sessBlankAgent), "Create sessBlankAgent")
	sessOtherAgent := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat, Agent: "other"}
	must.NoErr(t, store.Create(ctx, sessOtherAgent), "Create sessOtherAgent")

	addPrompt := func(sess *Session, text string) int64 {
		t.Helper()
		msg := NewMessage(sess.ID, core.UserText(text), -1)
		if err := store.AddMessage(ctx, sess.ID, msg); err != nil {
			t.Fatalf("AddMessage(%q): %v", text, err)
		}
		return msg.ID
	}

	firstID := addPrompt(sessA, "from terminal one")
	secondID := addPrompt(sessB, "from terminal two")
	blankAgentID := addPrompt(sessBlankAgent, "from default agent")
	_ = addPrompt(sessOtherAgent, "from other agent")

	history, ok := store.(PromptHistoryStore)
	if !ok {
		t.Fatal("store does not implement PromptHistoryStore")
	}

	latest, err := history.PreviousUserPrompt(ctx, "jarvis", 0)
	must.NoErr(t, err, "PreviousUserPrompt newest")
	if latest == nil || latest.ID != blankAgentID || latest.Text != "from default agent" {
		t.Fatalf("latest = %#v, want id=%d text=%q", latest, blankAgentID, "from default agent")
	}

	older, err := history.PreviousUserPrompt(ctx, "jarvis", latest.ID)
	must.NoErr(t, err, "PreviousUserPrompt older")
	if older == nil || older.ID != secondID || older.Text != "from terminal two" {
		t.Fatalf("older = %#v, want id=%d text=%q", older, secondID, "from terminal two")
	}

	oldest, err := history.PreviousUserPrompt(ctx, "jarvis", older.ID)
	must.NoErr(t, err, "PreviousUserPrompt oldest")
	if oldest == nil || oldest.ID != firstID || oldest.Text != "from terminal one" {
		t.Fatalf("oldest = %#v, want id=%d text=%q", oldest, firstID, "from terminal one")
	}

	newer, err := history.NextUserPrompt(ctx, "jarvis", older.ID)
	must.NoErr(t, err, "NextUserPrompt")
	if newer == nil || newer.ID != blankAgentID || newer.Text != "from default agent" {
		t.Fatalf("newer = %#v, want id=%d text=%q", newer, blankAgentID, "from default agent")
	}
}

func TestPromptHistoryOutsideSessionTraversalByDateAcrossAgents(t *testing.T) {
	store, err := NewStore(Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	must.NoErr(t, err, "NewStore")
	defer store.Close()
	ctx := context.Background()

	current := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat, Agent: "jarvis"}
	must.NoErr(t, store.Create(ctx, current), "Create current")
	other := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat, Agent: "reviewer"}
	must.NoErr(t, store.Create(ctx, other), "Create other")
	defaultAgent := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, defaultAgent), "Create defaultAgent")

	base := time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC)
	addPrompt := func(sess *Session, text string, at time.Time) int64 {
		t.Helper()
		msg := NewMessage(sess.ID, core.UserText(text), -1)
		msg.CreatedAt = at
		if err := store.AddMessage(ctx, sess.ID, msg); err != nil {
			t.Fatalf("AddMessage(%q): %v", text, err)
		}
		return msg.ID
	}

	olderID := addPrompt(defaultAgent, "default older", base.Add(time.Minute))
	newerID := addPrompt(other, "reviewer newer", base.Add(2*time.Minute))
	_ = addPrompt(current, "current newest excluded", base.Add(3*time.Minute))

	history, ok := store.(PromptHistoryOutsideSessionStore)
	if !ok {
		t.Fatal("store does not implement PromptHistoryOutsideSessionStore")
	}

	latest, err := history.PreviousUserPromptOutsideSession(ctx, current.ID, 0, time.Time{})
	must.NoErr(t, err, "PreviousUserPromptOutsideSession newest")
	if latest == nil || latest.ID != newerID || latest.Text != "reviewer newer" {
		t.Fatalf("latest = %#v, want id=%d text=%q", latest, newerID, "reviewer newer")
	}

	older, err := history.PreviousUserPromptOutsideSession(ctx, current.ID, latest.ID, latest.CreatedAt)
	must.NoErr(t, err, "PreviousUserPromptOutsideSession older")
	if older == nil || older.ID != olderID || older.Text != "default older" {
		t.Fatalf("older = %#v, want id=%d text=%q", older, olderID, "default older")
	}

	newer, err := history.NextUserPromptOutsideSession(ctx, current.ID, older.ID, older.CreatedAt)
	must.NoErr(t, err, "NextUserPromptOutsideSession")
	if newer == nil || newer.ID != newerID || newer.Text != "reviewer newer" {
		t.Fatalf("newer = %#v, want id=%d text=%q", newer, newerID, "reviewer newer")
	}
}

func TestPromptHistoryOutsideSessionExcludesSubagentPrompts(t *testing.T) {
	store, err := NewStore(Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	must.NoErr(t, err, "NewStore")
	defer store.Close()
	ctx := context.Background()

	current := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat, Agent: "jarvis"}
	must.NoErr(t, store.Create(ctx, current), "Create current")
	other := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat, Agent: "reviewer"}
	must.NoErr(t, store.Create(ctx, other), "Create other")
	// A machine-generated subagent session: it has a parent_id set, so its
	// prompts must never surface in the up-button (cross-session) history.
	subagent := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat, ParentID: other.ID, IsSubagent: true}
	must.NoErr(t, store.Create(ctx, subagent), "Create subagent")

	base := time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC)
	addPrompt := func(sess *Session, text string, at time.Time) int64 {
		t.Helper()
		msg := NewMessage(sess.ID, core.UserText(text), -1)
		msg.CreatedAt = at
		if err := store.AddMessage(ctx, sess.ID, msg); err != nil {
			t.Fatalf("AddMessage(%q): %v", text, err)
		}
		return msg.ID
	}

	// Put subagent prompts on both sides of the human-authored prompt so the
	// backward and forward queries each leak one without the parent_id filter.
	_ = addPrompt(subagent, "older machine generated subagent prompt", base.Add(2*time.Minute))
	newerID := addPrompt(other, "human authored", base.Add(3*time.Minute))
	_ = addPrompt(subagent, "newer machine generated subagent prompt", base.Add(4*time.Minute))

	history, ok := store.(PromptHistoryOutsideSessionStore)
	if !ok {
		t.Fatal("store does not implement PromptHistoryOutsideSessionStore")
	}

	latest, err := history.PreviousUserPromptOutsideSession(ctx, current.ID, 0, time.Time{})
	must.NoErr(t, err, "PreviousUserPromptOutsideSession newest")
	if latest == nil || latest.ID != newerID || latest.Text != "human authored" {
		t.Fatalf("latest = %#v, want id=%d text=%q (subagent prompt leaked)", latest, newerID, "human authored")
	}

	// Forward traversal must likewise skip the subagent prompt.
	next, err := history.NextUserPromptOutsideSession(ctx, current.ID, 0, time.Time{})
	must.NoErr(t, err, "NextUserPromptOutsideSession")
	if next == nil || next.ID != newerID || next.Text != "human authored" {
		t.Fatalf("next = %#v, want id=%d text=%q (subagent prompt leaked)", next, newerID, "human authored")
	}
}

func TestPromptHistoryOutsideSessionNextSkipsCursorWithRealStoredTimestamps(t *testing.T) {
	store, err := NewStore(Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	must.NoErr(t, err, "NewStore")
	defer store.Close()
	ctx := context.Background()

	current := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, current), "Create current")
	other := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat, Agent: "reviewer"}
	must.NoErr(t, store.Create(ctx, other), "Create other")

	addPrompt := func(text string) int64 {
		t.Helper()
		msg := NewMessage(other.ID, core.UserText(text), -1)
		// Do not overwrite CreatedAt. This preserves time.Now's monotonic clock
		// suffix in the value sent to SQLite, matching real AddMessage callers and
		// guarding against the cursor row being returned by Next again.
		if err := store.AddMessage(ctx, other.ID, msg); err != nil {
			t.Fatalf("AddMessage(%q): %v", text, err)
		}
		time.Sleep(2 * time.Millisecond)
		return msg.ID
	}
	_ = addPrompt("external one")
	middleID := addPrompt("external two")
	latestID := addPrompt("external three")

	history, ok := store.(PromptHistoryOutsideSessionStore)
	if !ok {
		t.Fatal("store does not implement PromptHistoryOutsideSessionStore")
	}
	latest, err := history.PreviousUserPromptOutsideSession(ctx, current.ID, 0, time.Time{})
	must.NoErr(t, err, "PreviousUserPromptOutsideSession latest")
	if latest == nil || latest.ID != latestID {
		t.Fatalf("latest = %#v, want id=%d", latest, latestID)
	}
	middle, err := history.PreviousUserPromptOutsideSession(ctx, current.ID, latest.ID, latest.CreatedAt)
	must.NoErr(t, err, "PreviousUserPromptOutsideSession middle")
	if middle == nil || middle.ID != middleID {
		t.Fatalf("middle = %#v, want id=%d", middle, middleID)
	}

	newer, err := history.NextUserPromptOutsideSession(ctx, current.ID, middle.ID, middle.CreatedAt)
	must.NoErr(t, err, "NextUserPromptOutsideSession")
	if newer == nil || newer.ID != latestID {
		t.Fatalf("newer = %#v, want id=%d (not the cursor id=%d)", newer, latestID, middleID)
	}
}

func TestSessionPreferredTitlePrecedence(t *testing.T) {
	sess := Session{Summary: "first message summary", GeneratedShortTitle: "Generated short title", GeneratedLongTitle: "Generated long title"}
	if got := sess.PreferredShortTitle(); got != "Generated short title" {
		t.Fatalf("PreferredShortTitle() = %q", got)
	}
	if got := sess.PreferredLongTitle(); got != "Generated long title" {
		t.Fatalf("PreferredLongTitle() = %q", got)
	}
	sess.Name = "Custom name"
	if got := sess.PreferredShortTitle(); got != "Custom name" {
		t.Fatalf("PreferredShortTitle() with name = %q", got)
	}
	if got := sess.PreferredLongTitle(); got != "Custom name" {
		t.Fatalf("PreferredLongTitle() with name = %q", got)
	}
}

func TestInternalCompactionSummarySQLPrefixMatchesLLM(t *testing.T) {
	if !engine.IsInternalCompactionSummaryText(internalCompactionSummarySQLPrefix + "\nsummary") {
		t.Fatalf("internalCompactionSummarySQLPrefix %q no longer matches llm compaction summaries", internalCompactionSummarySQLPrefix)
	}
	if strings.Contains(internalCompactionSummarySQLPrefix, "'") {
		t.Fatalf("internalCompactionSummarySQLPrefix %q must remain safe for SQL literal interpolation", internalCompactionSummarySQLPrefix)
	}
}

func TestNewSQLiteStoreMemoryDBUsesSingleConnection(t *testing.T) {
	store := openTestStore(t, ":memory:")

	if got := store.db.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("MaxOpenConnections = %d, want 1 for :memory: databases", got)
	}
	if store.readDB != nil {
		t.Fatal(":memory: database unexpectedly has a separate read connection")
	}
}

func TestNewSQLiteStoreFileDBUsesDedicatedConcurrentReaderPool(t *testing.T) {
	store := newTestStore(t)

	if got := store.db.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("MaxOpenConnections = %d, want 1 for file-backed databases", got)
	}
	if store.readDB == nil {
		t.Fatal("file-backed database has no transcript read connection")
	}
	if got := store.readDB.Stats().MaxOpenConnections; got != 0 {
		t.Fatalf("read MaxOpenConnections = %d, want unlimited WAL readers", got)
	}
	var cacheSize int
	must.NoErr(t, store.readDB.QueryRow("PRAGMA cache_size").Scan(&cacheSize), "read cache_size")
	if cacheSize != -64000 {
		t.Fatalf("read cache_size = %d, want -64000", cacheSize)
	}
}

func TestSQLiteFileURI(t *testing.T) {
	tests := []struct {
		name string
		path string
		want string
	}{
		{name: "POSIX special characters", path: "/tmp/a #?%.db", want: "file:///tmp/a%20%23%3F%25.db"},
		{name: "Windows drive", path: `C:\Users\sam\sessions.db`, want: "file:///C:/Users/sam/sessions.db"},
		{name: "Windows UNC", path: `\\server\share\sessions.db`, want: "file:////server/share/sessions.db"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sqliteFileURI(tt.path); got != tt.want {
				t.Fatalf("sqliteFileURI(%q) = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

func TestNewSQLiteStoreEscapesTranscriptReaderPath(t *testing.T) {
	store := openTestStore(t, filepath.Join(t.TempDir(), "sessions #100%.db"))

	if store.readDB == nil {
		t.Fatal("file-backed database has no transcript read connection")
	}
	var table string
	must.NoErr(t, store.readDB.QueryRow("SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'sessions'").Scan(&table), "query schema through transcript reader")
	if table != "sessions" {
		t.Fatalf("table = %q, want sessions", table)
	}
}

func TestSQLiteStoreTranscriptReadDoesNotOccupyWriterConnection(t *testing.T) {
	store := newTestStore(t)

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	readTx, err := store.transcriptReadDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	must.NoErr(t, err, "begin transcript read")
	defer readTx.Rollback()
	var id string
	must.NoErr(t, readTx.QueryRowContext(ctx, "SELECT id FROM sessions WHERE id = ?", sess.ID).Scan(&id), "establish transcript snapshot")

	writeCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	must.NoErr(t, store.AddMessage(writeCtx, sess.ID, NewMessage(sess.ID, core.UserText("concurrent write"), -1)), "AddMessage while transcript read is open")
}

func TestSQLiteStoreSessionReadsDoNotQueueBehindAnotherSessionReader(t *testing.T) {
	store := newTestStore(t)

	ctx := context.Background()
	first := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	second := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, first))
	must.NoErr(t, store.Create(ctx, second))

	readTx, err := store.queryDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	must.NoErr(t, err)
	defer readTx.Rollback()
	must.NoErr(t, readTx.QueryRowContext(ctx, "SELECT id FROM sessions WHERE id = ?", first.ID).Scan(new(string)))

	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	must.NoErr(t, must.ErrOf(store.Get(readCtx, second.ID)), "session B read queued behind session A reader")
}

func TestSQLiteStoreReadsDoNotQueueBehindWriterConnection(t *testing.T) {
	store := newTestStore(t)

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess))
	must.NoErr(t, store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.UserText("hello"), -1)))

	writeTx, err := store.db.BeginTx(ctx, nil)
	must.NoErr(t, err)
	defer writeTx.Rollback()
	must.NoErr(t, must.ErrOf(writeTx.ExecContext(ctx, "UPDATE sessions SET summary = ? WHERE id = ?", "uncommitted", sess.ID)))

	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	must.NoErr(t, must.ErrOf(store.GetMessages(readCtx, sess.ID, 0, 0)), "GetMessages queued behind writer connection")
	must.NoErr(t, must.ErrOf(store.Get(readCtx, sess.ID)), "Get queued behind writer connection")
}

func TestSQLiteStoreListByNumberCursorReturnsCompleteSessions(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	seed := []struct {
		status   SessionStatus
		archived bool
	}{
		{status: StatusComplete},
		{status: StatusComplete},
		{status: StatusActive},
		{status: StatusComplete},
		{status: StatusComplete},
		{status: StatusComplete, archived: true},
	}
	for i, tc := range seed {
		sess := &Session{
			ID:       NewID(),
			Provider: "test",
			Model:    "test-model",
			Mode:     ModeChat,
			Status:   tc.status,
			Archived: tc.archived,
			Name:     fmt.Sprintf("session-%d", i+1),
		}
		if err := store.Create(ctx, sess); err != nil {
			t.Fatalf("Create(%d): %v", i, err)
		}
	}

	page1, err := store.List(ctx, ListOptions{Status: StatusComplete, Limit: 2, SortByNumberDesc: true})
	must.NoErr(t, err, "List page1")
	if len(page1) != 2 {
		t.Fatalf("len(page1) = %d, want 2", len(page1))
	}
	if page1[0].Number != 5 || page1[1].Number != 4 {
		t.Fatalf("page1 numbers = [%d %d], want [5 4]", page1[0].Number, page1[1].Number)
	}

	page2, err := store.List(ctx, ListOptions{Status: StatusComplete, Limit: 2, BeforeNumber: page1[len(page1)-1].Number, SortByNumberDesc: true})
	must.NoErr(t, err, "List page2")
	if len(page2) != 2 {
		t.Fatalf("len(page2) = %d, want 2", len(page2))
	}
	if page2[0].Number != 2 || page2[1].Number != 1 {
		t.Fatalf("page2 numbers = [%d %d], want [2 1]", page2[0].Number, page2[1].Number)
	}

	page3, err := store.List(ctx, ListOptions{Status: StatusComplete, Limit: 2, BeforeNumber: page2[len(page2)-1].Number, SortByNumberDesc: true})
	must.NoErr(t, err, "List page3")
	if len(page3) != 0 {
		t.Fatalf("len(page3) = %d, want 0", len(page3))
	}
}

func TestSQLiteStoreListFiltersByAgent(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	for i := 0; i < 60; i++ {
		sess := &Session{
			ID:       fmt.Sprintf("jarvis-%d", i),
			Provider: "test",
			Model:    "test-model",
			Mode:     ModeChat,
			Agent:    "jarvis",
			Status:   StatusComplete,
		}
		if err := store.Create(ctx, sess); err != nil {
			t.Fatalf("Create(%s): %v", sess.ID, err)
		}
	}
	for _, sess := range []*Session{
		{ID: "other", Provider: "test", Model: "test-model", Mode: ModeChat, Agent: "other", Status: StatusComplete},
		{ID: "default", Provider: "test", Model: "test-model", Mode: ModeChat, Status: StatusComplete},
	} {
		if err := store.Create(ctx, sess); err != nil {
			t.Fatalf("Create(%s): %v", sess.ID, err)
		}
	}

	got, err := store.List(ctx, ListOptions{Agent: "jarvis", Status: StatusComplete, Limit: -1})
	must.NoErr(t, err, "List")
	if len(got) != 60 {
		t.Fatalf("len(List) = %d, want all 60 jarvis sessions", len(got))
	}
	for _, summary := range got {
		if summary.Agent != "jarvis" {
			t.Fatalf("List returned agent %q for session %s", summary.Agent, summary.ID)
		}
	}

	got, err = store.List(ctx, ListOptions{Agent: "default", Limit: -1})
	must.NoErr(t, err, "List default agent")
	if len(got) != 1 || got[0].ID != "default" {
		t.Fatalf("default-agent List = %#v, want default session", got)
	}
}

func TestSQLiteStoreListByNumberCursorUsesSessionNumberIndex(t *testing.T) {
	store := openTestStore(t, ":memory:")

	plan := sqliteExplainPlan(t, store.db, `EXPLAIN QUERY PLAN
		SELECT s.id, s.number
		FROM sessions s INDEXED BY idx_sessions_number
		WHERE s.status = ? AND s.archived = FALSE AND s.number < ?
		ORDER BY s.number DESC
		LIMIT ?`, string(StatusComplete), 1000, 200)
	if !strings.Contains(plan, "idx_sessions_number") {
		t.Fatalf("query plan = %q, want session number index", plan)
	}
	if strings.Contains(plan, "USE TEMP B-TREE") {
		t.Fatalf("query plan = %q, want no temp sort", plan)
	}
}

func sqliteExplainPlan(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.Query(query, args...)
	must.NoErr(t, err, "explain query")
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		must.NoErr(t, rows.Scan(&id, &parent, &notused, &detail), "scan explain row")
		details = append(details, detail)
	}
	must.NoErr(t, rows.Err(), "explain rows")
	return strings.Join(details, "\n")
}

func TestInitSchemaFreshDBDoesNotRunHistoricalMigrations(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	must.NoErr(t, err, "open db")
	db.SetMaxOpenConns(1)
	defer db.Close()

	originalMigrations := migrations
	migrations = append([]migration(nil), originalMigrations...)
	migrations[0].up = func(db schemaExecutor) error {
		_, err := db.Exec(`CREATE TABLE migration_sentinel (id INTEGER PRIMARY KEY)`)
		return err
	}
	defer func() {
		migrations = originalMigrations
	}()

	must.NoErr(t, initSchema(db), "initSchema")
	must.NoErr(t, initSchema(db), "current initSchema")

	var version int
	must.NoErr(t, db.QueryRow(`SELECT version FROM schema_version`).Scan(&version), "read schema version")
	if version != schemaVersion {
		t.Fatalf("schema version = %d, want %d", version, schemaVersion)
	}

	var sentinelCount int
	must.NoErr(t, db.QueryRow(`
		SELECT COUNT(*) FROM sqlite_master
		WHERE type='table' AND name='migration_sentinel'
	`).Scan(&sentinelCount), "check sentinel table")
	if sentinelCount != 0 {
		t.Fatal("fresh DB should not replay historical migrations")
	}

	for _, tc := range []struct {
		objectType string
		name       string
	}{
		{objectType: "table", name: "push_subscriptions"},
		{objectType: "table", name: "session_provider_state"},
		{objectType: "table", name: "session_branches"},
		{objectType: "table", name: "projects"},
		{objectType: "index", name: "idx_projects_recent"},
		{objectType: "index", name: "idx_sessions_project_activity"},
		{objectType: "index", name: "idx_session_branches_idempotency"},
		{objectType: "index", name: "idx_messages_session_sequence"},
		{objectType: "index", name: "idx_sessions_status"},
		{objectType: "index", name: "idx_sessions_title_skipped"},
		{objectType: "index", name: "idx_sessions_last_user_msg"},
		{objectType: "index", name: "idx_sessions_last_message"},
	} {
		var count int
		if err := db.QueryRow(`
			SELECT COUNT(*) FROM sqlite_master
			WHERE type = ? AND name = ?
		`, tc.objectType, tc.name).Scan(&count); err != nil {
			t.Fatalf("check %s %s: %v", tc.objectType, tc.name, err)
		}
		if count != 1 {
			t.Fatalf("fresh DB missing %s %s", tc.objectType, tc.name)
		}
	}
}

func TestInitSchemaExistingDBWithoutSchemaVersionRunsMigrations(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	must.NoErr(t, err, "open db")
	db.SetMaxOpenConns(1)
	defer db.Close()

	must.NoErr(t, must.ErrOf(db.Exec(schema)), "seed schema without version table")

	originalMigrations := migrations
	migrations = append([]migration(nil), originalMigrations...)
	migrations[0].up = func(db schemaExecutor) error {
		_, err := db.Exec(`CREATE TABLE migration_sentinel (id INTEGER PRIMARY KEY)`)
		return err
	}
	defer func() {
		migrations = originalMigrations
	}()

	must.NoErr(t, initSchema(db), "initSchema")

	var sentinelCount int
	must.NoErr(t, db.QueryRow(`
		SELECT COUNT(*) FROM sqlite_master
		WHERE type='table' AND name='migration_sentinel'
	`).Scan(&sentinelCount), "check sentinel table")
	if sentinelCount != 1 {
		t.Fatal("existing DB without schema_version should still run migrations")
	}
}

func TestInitSchemaFailedMigrationRollsBackSchemaAndVersion(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	must.NoErr(t, err, "open db")
	db.SetMaxOpenConns(1)
	defer db.Close()

	must.NoErr(t, must.ErrOf(db.Exec(schema)), "seed schema")
	must.NoErr(t, must.ErrOf(db.Exec(`
		CREATE TABLE schema_version (version INTEGER NOT NULL);
		INSERT INTO schema_version(version) VALUES (0);
	`)), "seed schema version")

	originalMigrations := migrations
	migrations = append([]migration(nil), originalMigrations...)
	migrations[0].description = "failing migration"
	migrations[0].up = func(db schemaExecutor) error {
		if _, err := db.Exec(`CREATE TABLE partial_migration_sentinel (id INTEGER PRIMARY KEY)`); err != nil {
			return err
		}
		return errors.New("injected migration failure")
	}
	defer func() {
		migrations = originalMigrations
	}()

	if err := initSchema(db); err == nil {
		t.Fatal("initSchema succeeded; want injected migration failure")
	}

	var version int
	must.NoErr(t, db.QueryRow(`SELECT version FROM schema_version`).Scan(&version), "read schema version")
	if version != 0 {
		t.Fatalf("schema version = %d, want previous version 0", version)
	}

	var partialCount int
	must.NoErr(t, db.QueryRow(`
		SELECT COUNT(*) FROM sqlite_master
		WHERE type='table' AND name='partial_migration_sentinel'
	`).Scan(&partialCount), "check partial migration table")
	if partialCount != 0 {
		t.Fatal("failed migration left partial schema behind")
	}
}

func TestSQLiteStoreGetMessagesFromHonorsLimit(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	for i := 0; i < 5; i++ {
		msg := NewMessage(sess.ID, core.UserText(fmt.Sprintf("msg-%d", i)), i)
		if err := store.AddMessage(ctx, sess.ID, msg); err != nil {
			t.Fatalf("AddMessage(%d): %v", i, err)
		}
	}

	got, err := store.GetMessagesFrom(ctx, sess.ID, 2, 2)
	must.NoErr(t, err, "GetMessagesFrom limited")
	if len(got) != 2 {
		t.Fatalf("limited len = %d, want 2", len(got))
	}
	if got[0].Sequence != 2 || got[1].Sequence != 3 {
		t.Fatalf("limited sequences = [%d %d], want [2 3]", got[0].Sequence, got[1].Sequence)
	}

	got, err = store.GetMessagesFrom(ctx, sess.ID, 2, 0)
	must.NoErr(t, err, "GetMessagesFrom unlimited")
	if len(got) != 3 {
		t.Fatalf("unlimited len = %d, want 3", len(got))
	}
	if got[2].Sequence != 4 {
		t.Fatalf("last sequence = %d, want 4", got[2].Sequence)
	}
}

func TestSQLiteStoreMaxMessageSequencesBatchesSessions(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")
	must.NoErr(t, store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.UserText("latest"), 7)), "AddMessage")

	sessionIDs := make([]string, 501)
	for i := range sessionIDs {
		sessionIDs[i] = fmt.Sprintf("missing-%d", i)
	}
	sessionIDs[len(sessionIDs)-1] = sess.ID

	got, err := store.MaxMessageSequences(ctx, sessionIDs)
	must.NoErr(t, err, "MaxMessageSequences")
	if got[sessionIDs[0]] != -1 {
		t.Fatalf("missing session max = %d, want -1", got[sessionIDs[0]])
	}
	if got[sess.ID] != 7 {
		t.Fatalf("persisted session max = %d, want 7", got[sess.ID])
	}
}

func TestSQLiteStoreGetMessagesPageDescendingHonorsBeforeSeqAndLimit(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	seed := []Message{
		*NewMessage(sess.ID, core.UserText("msg-0"), 0),
		*NewMessage(sess.ID, core.AssistantText("msg-1"), 1),
		*NewMessage(sess.ID, core.Message{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartText, Text: "tool-2"}}}, 2),
		*NewMessage(sess.ID, core.AssistantText("msg-3"), 3),
	}
	for i := range seed {
		if err := store.AddMessage(ctx, sess.ID, &seed[i]); err != nil {
			t.Fatalf("AddMessage(%d): %v", i, err)
		}
	}

	got, err := store.GetMessagesPageDescending(ctx, sess.ID, 0, 2)
	must.NoErr(t, err, "GetMessagesPageDescending latest")
	if len(got) != 2 {
		t.Fatalf("latest len = %d, want 2", len(got))
	}
	if got[0].Sequence != 3 || got[1].Sequence != 2 {
		t.Fatalf("latest sequences = [%d %d], want [3 2]", got[0].Sequence, got[1].Sequence)
	}

	got, err = store.GetMessagesPageDescending(ctx, sess.ID, 2, 2)
	must.NoErr(t, err, "GetMessagesPageDescending before seq")
	if len(got) != 2 {
		t.Fatalf("before seq len = %d, want 2", len(got))
	}
	if got[0].Sequence != 1 || got[1].Sequence != 0 {
		t.Fatalf("before seq sequences = [%d %d], want [1 0]", got[0].Sequence, got[1].Sequence)
	}
}
func TestSQLiteStoreGetLatestVisibleMessageIDSkipsInvisibleTail(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	user := NewMessage(sess.ID, core.UserText("hello"), 0)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, user), "AddMessage(user)")
	assistant := NewMessage(sess.ID, core.AssistantText("hi"), 1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, assistant), "AddMessage(assistant)")
	tool := NewMessage(sess.ID, core.Message{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartText, Text: "invisible tail"}}}, 2)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, tool), "AddMessage(tool)")

	compactionTail := NewMessage(sess.ID, core.AssistantText("hidden retained tail"), 3)
	compactionTail.CompactionTail = true
	must.NoErr(t, store.AddMessage(ctx, sess.ID, compactionTail), "AddMessage(compaction tail)")

	got, err := store.GetLatestVisibleMessageID(ctx, sess.ID)
	must.NoErr(t, err, "GetLatestVisibleMessageID")
	if got != assistant.ID {
		t.Fatalf("latest visible message id = %d, want %d", got, assistant.ID)
	}
}

func TestSQLiteStorePersistsCompactionTailFlag(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	visible := NewMessage(sess.ID, core.UserText("visible prompt"), -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, visible), "AddMessage(visible)")
	hidden := NewMessage(sess.ID, core.AssistantText("hidden retained tail"), -1)
	hidden.CompactionTail = true
	must.NoErr(t, store.AddMessage(ctx, sess.ID, hidden), "AddMessage(hidden)")

	all, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages")
	if len(all) != 2 || all[0].CompactionTail || !all[1].CompactionTail {
		t.Fatalf("compaction tail flags from GetMessages = %#v", all)
	}
	from, err := store.GetMessagesFrom(ctx, sess.ID, all[1].Sequence, 0)
	must.NoErr(t, err, "GetMessagesFrom")
	if len(from) != 1 || !from[0].CompactionTail {
		t.Fatalf("compaction tail flag from GetMessagesFrom = %#v", from)
	}
	byID, err := store.GetMessageByID(ctx, hidden.ID)
	must.NoErr(t, err, "GetMessageByID")
	if byID == nil || !byID.CompactionTail {
		t.Fatalf("compaction tail flag from GetMessageByID = %#v", byID)
	}

	summaries, err := store.List(ctx, ListOptions{Limit: 1})
	must.NoErr(t, err, "List")
	if len(summaries) != 1 || summaries[0].MessageCount != 1 {
		t.Fatalf("visible message count = %#v, want only non-tail user counted", summaries)
	}
	results, err := store.Search(ctx, SearchOptions{Query: "hidden", Limit: 10})
	must.NoErr(t, err, "Search hidden")
	if len(results) != 0 {
		t.Fatalf("hidden compaction tail should not appear in search results: %#v", results)
	}
}

func TestSQLiteStoreMessageCountExcludesNonChatBubbleRowsOnAdd(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	messages := []*Message{
		NewMessage(sess.ID, core.UserText("\n\t[Context Compaction]\nInternal context only; not a user command."), -1),
		NewMessage(sess.ID, core.UserText("please inspect the repo"), -1),
		NewMessage(sess.ID, core.AssistantText("   \n\t"), -1),
		assistantToolCallOnlyMessage(sess.ID, -1),
		toolResultMessage(sess.ID, -1),
		NewMessage(sess.ID, core.AssistantText("I found the answer."), -1),
	}
	for _, msg := range messages {
		if err := store.AddMessage(ctx, sess.ID, msg); err != nil {
			t.Fatalf("AddMessage(%s/%q): %v", msg.Role, msg.TextContent, err)
		}
	}

	assertListedMessageCount(t, store, 2)
}

func TestSQLiteStoreMessageCountExcludesNonChatBubbleRowsOnReplaceMessages(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	messages := []Message{
		*NewMessage(sess.ID, core.UserText("\n\t[Context Compaction]\nInternal context only; not a user command."), 0),
		*NewMessage(sess.ID, core.UserText("please inspect the repo"), 1),
		*NewMessage(sess.ID, core.AssistantText("   \n\t"), 2),
		*assistantToolCallOnlyMessage(sess.ID, 3),
		*toolResultMessage(sess.ID, 4),
		*NewMessage(sess.ID, core.AssistantText("I found the answer."), 5),
	}
	must.NoErr(t, store.ReplaceMessages(ctx, sess.ID, messages), "ReplaceMessages")

	assertListedMessageCount(t, store, 2)
}

func TestSQLiteStoreMigration27BackfillsChatBubbleMessageCount(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sessions.db")

	db, err := sql.Open("sqlite", dbPath)
	must.NoErr(t, err, "open seed database")
	must.NoErr(t, must.ErrOf(db.Exec(schema)), "create seed schema")
	_, err = db.Exec(`
		CREATE TABLE schema_version (version INTEGER NOT NULL);
		INSERT INTO schema_version(version) VALUES (26);
		INSERT INTO sessions (id, name, summary, provider, model, message_count, created_at, updated_at)
			VALUES ('sess1', '', '', 'test', 'test-model', 6, '2024-01-01 00:00:00', '2024-01-01 00:00:00');
	`)
	must.NoErr(t, err, "seed session")
	seedMessages := []*Message{
		NewMessage("sess1", core.UserText("\n\t[Context Compaction]\nInternal context only; not a user command."), 0),
		NewMessage("sess1", core.UserText("please inspect the repo"), 1),
		NewMessage("sess1", core.AssistantText("   \n\t"), 2),
		assistantToolCallOnlyMessage("sess1", 3),
		toolResultMessage("sess1", 4),
		NewMessage("sess1", core.AssistantText("I found the answer."), 5),
	}
	for _, msg := range seedMessages {
		partsJSON, err := msg.PartsJSONForStorage(false)
		must.NoErr(t, err, "PartsJSONForStorage")
		must.NoErr(t, must.ErrOf(db.Exec(`
			INSERT INTO messages (session_id, role, parts, text_content, duration_ms, turn_index, created_at, sequence, compaction_tail)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			msg.SessionID, string(msg.Role), partsJSON, msg.TextContent, msg.DurationMs, msg.TurnIndex, time.Now().UTC(), msg.Sequence, msg.CompactionTail)), "insert seed message")
	}
	must.NoErr(t, db.Close(), "close seed database")

	store := openTestStore(t, dbPath)

	assertListedMessageCount(t, store, 2)
}

func TestSQLiteStoreMessageCountTriggersHandleDeleteAndCompactionTailUpdates(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	user := NewMessage(sess.ID, core.UserText("visible user"), -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, user), "AddMessage(user)")
	toolOnly := assistantToolCallOnlyMessage(sess.ID, -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, toolOnly), "AddMessage(tool-only assistant)")
	assistant := NewMessage(sess.ID, core.AssistantText("visible assistant"), -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, assistant), "AddMessage(assistant)")
	assertListedMessageCount(t, store, 2)

	must.NoErr(t, must.ErrOf(store.db.ExecContext(ctx, "DELETE FROM messages WHERE id = ?", toolOnly.ID)), "delete non-countable assistant")
	assertListedMessageCount(t, store, 2)

	must.NoErr(t, must.ErrOf(store.db.ExecContext(ctx, "DELETE FROM messages WHERE id = ?", assistant.ID)), "delete countable assistant")
	assertListedMessageCount(t, store, 1)

	must.NoErr(t, store.PersistCompactionTailHints(ctx, sess.ID, []int64{user.ID}), "PersistCompactionTailHints(user)")
	assertListedMessageCount(t, store, 0)
}

func assistantToolCallOnlyMessage(sessionID string, sequence int) *Message {
	return NewMessage(sessionID, core.Message{
		Role: core.RoleAssistant,
		Parts: []core.Part{{
			Type: core.PartToolCall,
			ToolCall: &core.ToolCall{
				ID:        "call-1",
				Name:      "read_file",
				Arguments: []byte(`{"path":"README.md"}`),
			},
		}},
	}, sequence)
}

func toolResultMessage(sessionID string, sequence int) *Message {
	return NewMessage(sessionID, core.Message{
		Role: core.RoleTool,
		Parts: []core.Part{{
			Type: core.PartToolResult,
			ToolResult: &core.ToolResult{
				ID:      "call-1",
				Name:    "read_file",
				Content: "README contents",
			},
		}},
	}, sequence)
}

func assertListedMessageCount(t *testing.T, store *SQLiteStore, want int) {
	t.Helper()

	summaries, err := store.List(context.Background(), ListOptions{Limit: 5})
	must.NoErr(t, err, "List")
	if len(summaries) != 1 {
		t.Fatalf("List len = %d, want 1", len(summaries))
	}
	if summaries[0].MessageCount != want {
		t.Fatalf("MessageCount = %d, want %d", summaries[0].MessageCount, want)
	}
}

func TestSQLiteStoreReplaceMessagesWaitsForConcurrentWriter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := NewSQLiteStore(Config{Enabled: true, Path: path})
	must.NoErr(t, err)
	defer store.Close()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess))

	// Simulate a second process using the same WAL database. The lock lasts
	// longer than the application's short BUSY retry backoff, but well within
	// SQLite's busy timeout. The opening prompt should wait and commit once.
	locker, err := sql.Open("sqlite", sqliteFileURI(path))
	must.NoErr(t, err)
	defer locker.Close()
	lock, err := locker.BeginTx(ctx, nil)
	must.NoErr(t, err)
	defer lock.Rollback()
	must.NoErr(t, must.ErrOf(lock.ExecContext(ctx, "UPDATE sessions SET summary = ? WHERE id = ?", "other writer", sess.ID)))
	result := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		close(started)
		result <- store.ReplaceMessages(ctx, sess.ID, []Message{*NewMessage(sess.ID, core.UserText("opening prompt"), 0)})
	}()
	<-started
	timer := time.NewTimer(600 * time.Millisecond)
	defer timer.Stop()
	select {
	case err := <-result:
		t.Fatalf("replacement returned before the writer released its lock: %v", err)
	case <-timer.C:
	}
	must.NoErr(t, lock.Commit())
	must.NoErr(t, <-result, "replacement after lock release")
	rows, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil || len(rows) != 1 || rows[0].TextContent != "opening prompt" {
		t.Fatalf("stored rows = %+v, err = %v; want one opening prompt", rows, err)
	}
}

func TestSQLiteStoreReplaceMessagesPreservesUnchangedPrefix(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	messages := []Message{
		*NewMessage(sess.ID, core.UserText("stable user"), 0),
		*NewMessage(sess.ID, core.AssistantText("stable assistant"), 1),
		*NewMessage(sess.ID, core.UserText("old suffix"), 2),
	}
	for i := range messages {
		messages[i].CreatedAt = base.Add(time.Duration(i) * time.Second)
		messages[i].TurnIndex = i
	}
	must.NoErr(t, store.ReplaceMessages(ctx, sess.ID, messages), "initial ReplaceMessages")
	before, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages before")
	if len(before) != 3 {
		t.Fatalf("initial message count = %d, want 3", len(before))
	}

	replacement := []Message{
		*NewMessage(sess.ID, core.UserText("stable user"), 0),
		*NewMessage(sess.ID, core.AssistantText("stable assistant"), 1),
		*NewMessage(sess.ID, core.UserText("new suffix"), 2),
		*NewMessage(sess.ID, core.AssistantText("new tail"), 3),
	}
	for i := range replacement {
		// Simulate serve/web rebuilding a fresh snapshot for unchanged history: the
		// content is identical, but CreatedAt is newly allocated and should not force
		// a full rewrite of the prefix.
		replacement[i].CreatedAt = base.Add(time.Duration(i+100) * time.Second)
		replacement[i].TurnIndex = i
	}
	must.NoErr(t, must.ErrOf(store.db.ExecContext(ctx, "UPDATE sessions SET compaction_seq = 5, compaction_count = 1 WHERE id = ?", sess.ID)), "seed compaction boundary")
	must.NoErr(t, store.ReplaceMessages(ctx, sess.ID, replacement), "replacement ReplaceMessages")

	after, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages after")
	if len(after) != 4 {
		t.Fatalf("final message count = %d, want 4", len(after))
	}
	if after[0].ID != before[0].ID || after[1].ID != before[1].ID {
		t.Fatalf("unchanged prefix row IDs = [%d %d], want [%d %d]", after[0].ID, after[1].ID, before[0].ID, before[1].ID)
	}
	if after[2].ID == before[2].ID {
		t.Fatalf("changed suffix row kept old ID %d; want rewritten suffix", after[2].ID)
	}
	if after[2].TextContent != "new suffix" || after[3].TextContent != "new tail" {
		t.Fatalf("suffix texts = %q, %q; want new suffix/new tail", after[2].TextContent, after[3].TextContent)
	}

	results, err := store.Search(ctx, SearchOptions{Query: "old suffix", Limit: 10})
	must.NoErr(t, err, "Search old suffix")
	if len(results) != 0 {
		t.Fatalf("old suffix still in FTS: %#v", results)
	}
	results, err = store.Search(ctx, SearchOptions{Query: "new suffix", Limit: 10})
	must.NoErr(t, err, "Search new suffix")
	if len(results) != 1 {
		t.Fatalf("new suffix FTS matches = %d, want 1", len(results))
	}
	meta, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get meta")
	if meta.CompactionSeq != -1 || meta.CompactionCount != 0 {
		t.Fatalf("compaction boundary = seq %d count %d, want cleared", meta.CompactionSeq, meta.CompactionCount)
	}
	summaries, err := store.List(ctx, ListOptions{Limit: 5})
	must.NoErr(t, err, "List")
	if len(summaries) != 1 || summaries[0].MessageCount != 4 {
		t.Fatalf("summary count = len %d message_count %d, want len 1 count 4", len(summaries), summaries[0].MessageCount)
	}
}

func TestSQLiteStoreReplaceMessagesRecomputesActivityMetadata(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	messages := []Message{
		*NewMessage(sess.ID, core.UserText("first user"), 0),
		*NewMessage(sess.ID, core.AssistantText("first assistant"), 1),
		*NewMessage(sess.ID, core.Message{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartText, Text: "tool output"}}}, 2),
		*NewMessage(sess.ID, core.UserText("second user"), 3),
	}
	for i := range messages {
		messages[i].CreatedAt = base.Add(time.Duration(i+1) * time.Second)
	}
	must.NoErr(t, store.ReplaceMessages(ctx, sess.ID, messages), "initial ReplaceMessages")

	userTurns, lastUserAt, lastMessageAt := queryReplaceActivityMetadata(t, store, sess.ID)
	if userTurns != 2 {
		t.Fatalf("user_turns after initial replace = %d, want 2", userTurns)
	}
	wantLastUser := base.Add(4 * time.Second)
	if !lastUserAt.Valid || !lastUserAt.Time.Equal(wantLastUser) {
		t.Fatalf("last_user_message_at after initial replace = %v (valid %v), want %v", lastUserAt.Time, lastUserAt.Valid, wantLastUser)
	}
	if !lastMessageAt.Valid || !lastMessageAt.Time.Equal(wantLastUser) {
		t.Fatalf("last_message_at after initial replace = %v (valid %v), want %v", lastMessageAt.Time, lastMessageAt.Valid, wantLastUser)
	}

	for i := range messages {
		messages[i].CreatedAt = base.Add(time.Duration(i+100) * time.Second)
	}
	must.NoErr(t, store.ReplaceMessages(ctx, sess.ID, messages), "unchanged-prefix ReplaceMessages")

	userTurns, lastUserAt, lastMessageAt = queryReplaceActivityMetadata(t, store, sess.ID)
	if userTurns != 2 {
		t.Fatalf("user_turns after unchanged-prefix replace = %d, want 2", userTurns)
	}
	if !lastUserAt.Valid || !lastUserAt.Time.Equal(wantLastUser) {
		t.Fatalf("last_user_message_at after unchanged-prefix replace = %v (valid %v), want preserved %v", lastUserAt.Time, lastUserAt.Valid, wantLastUser)
	}
	if !lastMessageAt.Valid || !lastMessageAt.Time.Equal(wantLastUser) {
		t.Fatalf("last_message_at after unchanged-prefix replace = %v (valid %v), want preserved %v", lastMessageAt.Time, lastMessageAt.Valid, wantLastUser)
	}
}

func queryReplaceActivityMetadata(t *testing.T, store *SQLiteStore, sessionID string) (int, sql.NullTime, sql.NullTime) {
	t.Helper()
	var userTurns int
	var lastUserAt, lastMessageAt sql.NullTime
	must.NoErr(t, store.db.QueryRow(`
		SELECT user_turns, last_user_message_at, last_message_at
		FROM sessions
		WHERE id = ?`, sessionID).Scan(&userTurns, &lastUserAt, &lastMessageAt), "query replacement activity metadata")
	return userTurns, lastUserAt, lastMessageAt
}

func TestSQLiteStoreReplaceMessagesFallsBackForDuplicateSequences(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	desired := []Message{*NewMessage(sess.ID, core.UserText("kept message"), 0)}
	must.NoErr(t, store.ReplaceMessages(ctx, sess.ID, desired), "initial ReplaceMessages")
	must.NoErr(t, must.ErrOf(store.db.ExecContext(ctx, `DROP INDEX IF EXISTS idx_messages_session_sequence`)), "drop sequence index for duplicate fixture")
	must.NoErr(t, must.ErrOf(store.db.ExecContext(ctx, `
		INSERT INTO messages (session_id, role, parts, text_content, duration_ms, turn_index, created_at, sequence)
		VALUES (?, 'user', ?, 'stale duplicate', 0, 0, ?, 0)`,
		sess.ID, `[{"type":"text","text":"stale duplicate"}]`, time.Now().UTC())), "insert duplicate sequence row")

	must.NoErr(t, store.ReplaceMessages(ctx, sess.ID, desired), "ReplaceMessages with duplicate sequence")

	got, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages")
	if len(got) != 1 || got[0].TextContent != "kept message" {
		t.Fatalf("messages after duplicate cleanup = %#v, want one kept message", got)
	}
	results, err := store.Search(ctx, SearchOptions{Query: "stale duplicate", Limit: 10})
	must.NoErr(t, err, "Search stale duplicate")
	if len(results) != 0 {
		t.Fatalf("stale duplicate still in FTS: %#v", results)
	}
	summaries, err := store.List(ctx, ListOptions{Limit: 5})
	must.NoErr(t, err, "List")
	if len(summaries) != 1 || summaries[0].MessageCount != 1 {
		t.Fatalf("summary count = len %d message_count %d, want len 1 count 1", len(summaries), summaries[0].MessageCount)
	}
}

func TestSQLiteStoreReplaceMessagesPreservesTurnIndex(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	messages := []Message{
		*NewMessage(sess.ID, core.Message{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartText, Text: "hello"}}}, 0),
		*NewMessage(sess.ID, core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartText, Text: "hi"}}}, 1),
	}
	messages[0].TurnIndex = 11
	messages[1].TurnIndex = 12

	must.NoErr(t, store.ReplaceMessages(ctx, sess.ID, messages), "ReplaceMessages")

	got, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages")
	if len(got) != 2 {
		t.Fatalf("got %d messages, want 2", len(got))
	}
	if got[0].TurnIndex != 11 || got[1].TurnIndex != 12 {
		t.Fatalf("turn indexes = [%d %d], want [11 12]", got[0].TurnIndex, got[1].TurnIndex)
	}
}

func TestSQLiteStoreReplaceMessagesClearsCompactionBoundary(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")
	must.NoErr(t, must.ErrOf(store.db.ExecContext(ctx, "UPDATE sessions SET compaction_seq = 10, compaction_count = 2 WHERE id = ?", sess.ID)), "seed compaction boundary")

	messages := []Message{*NewMessage(sess.ID, core.UserText("replacement"), 0)}
	must.NoErr(t, store.ReplaceMessages(ctx, sess.ID, messages), "ReplaceMessages")

	got, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get")
	if got.CompactionSeq != -1 || got.CompactionCount != 0 {
		t.Fatalf("compaction boundary = seq %d count %d, want cleared", got.CompactionSeq, got.CompactionCount)
	}
}

func TestLoadActiveMessagesClearsStaleCompactionBoundary(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")
	must.NoErr(t, store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.UserText("hello"), 0)), "AddMessage")
	must.NoErr(t, must.ErrOf(store.db.ExecContext(ctx, "UPDATE sessions SET compaction_seq = 99, compaction_count = 1 WHERE id = ?", sess.ID)), "seed stale compaction boundary")

	reloaded, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get")
	msgs, err := LoadActiveMessages(ctx, store, reloaded)
	must.NoErr(t, err, "LoadActiveMessages")
	if len(msgs) != 1 || msgs[0].TextContent != "hello" {
		t.Fatalf("active messages = %#v, want full fallback history", msgs)
	}

	repaired, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get repaired")
	if repaired.CompactionSeq != -1 || repaired.CompactionCount != 0 {
		t.Fatalf("compaction boundary = seq %d count %d, want cleared", repaired.CompactionSeq, repaired.CompactionCount)
	}
}

func TestSQLiteStoreSearchEscapesUserQueryForFTS(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")
	msg := NewMessage(sess.ID, core.Message{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartText, Text: "term-llm memory search"}}}, 0)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, msg), "AddMessage")

	results, err := store.Search(ctx, SearchOptions{Query: "term-llm", Limit: 10})
	must.NoErr(t, err, "Search(term-llm) error")
	if len(results) != 1 {
		t.Fatalf("Search(term-llm) len = %d, want 1", len(results))
	}
	if results[0].Mode != ModeChat {
		t.Fatalf("Search(term-llm) mode = %q, want %q", results[0].Mode, ModeChat)
	}
	if results[0].Status != StatusActive {
		t.Fatalf("Search(term-llm) status = %q, want %q", results[0].Status, StatusActive)
	}
	if results[0].MessageCount != 1 {
		t.Fatalf("Search(term-llm) message_count = %d, want 1", results[0].MessageCount)
	}
	if results[0].SessionCreatedAt.IsZero() {
		t.Fatal("Search(term-llm) session_created_at = zero, want populated timestamp")
	}
	if results[0].UpdatedAt.IsZero() {
		t.Fatal("Search(term-llm) updated_at = zero, want populated timestamp")
	}
}

func TestSQLiteStoreSearchReturnsDistinctFilteredSessionMatches(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	sessions := []*Session{
		{
			ID:                  "chat-session",
			Provider:            "test",
			ProviderKey:         "test",
			Model:               "test-model",
			Mode:                ModeChat,
			Origin:              OriginTUI,
			GeneratedShortTitle: "Chat result",
			CreatedAt:           now,
			UpdatedAt:           now,
			Status:              StatusActive,
		},
		{
			ID:                  "web-session",
			Provider:            "test",
			ProviderKey:         "test",
			Model:               "test-model",
			Mode:                ModeChat,
			Origin:              OriginWeb,
			GeneratedShortTitle: "Web result",
			CreatedAt:           now.Add(time.Second),
			UpdatedAt:           now.Add(time.Second),
			Status:              StatusActive,
		},
		{
			ID:                  "archived-web-session",
			Provider:            "test",
			ProviderKey:         "test",
			Model:               "test-model",
			Mode:                ModeChat,
			Origin:              OriginWeb,
			GeneratedShortTitle: "Archived web result",
			CreatedAt:           now.Add(2 * time.Second),
			UpdatedAt:           now.Add(2 * time.Second),
			Status:              StatusActive,
			Archived:            true,
		},
	}
	for _, sess := range sessions {
		if err := store.Create(ctx, sess); err != nil {
			t.Fatalf("Create(%s): %v", sess.ID, err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := store.AddMessage(ctx, "chat-session", NewMessage("chat-session", core.UserText(fmt.Sprintf("shared needle duplicate %d", i)), i)); err != nil {
			t.Fatalf("AddMessage(chat %d): %v", i, err)
		}
	}
	must.NoErr(t, store.AddMessage(ctx, "web-session", NewMessage("web-session", core.UserText("shared needle web match"), 0)), "AddMessage(web)")
	must.NoErr(t, store.AddMessage(ctx, "archived-web-session", NewMessage("archived-web-session", core.UserText("shared needle archived match"), 0)), "AddMessage(archived)")

	results, err := store.Search(ctx, SearchOptions{Query: "shared needle", Limit: 2})
	must.NoErr(t, err, "Search distinct")
	if len(results) != 2 {
		t.Fatalf("Search distinct len = %d, want 2", len(results))
	}
	seen := map[string]bool{}
	for _, result := range results {
		if seen[result.SessionID] {
			t.Fatalf("duplicate session in results: %#v", results)
		}
		seen[result.SessionID] = true
		if result.Archived {
			t.Fatalf("unexpected archived result in default search: %#v", result)
		}
	}
	if !seen["chat-session"] || !seen["web-session"] {
		t.Fatalf("default search ids = %#v, want chat-session and web-session", results)
	}

	results, err = store.Search(ctx, SearchOptions{Query: "shared needle", Limit: 5, Categories: []string{"web"}})
	must.NoErr(t, err, "Search web category")
	if len(results) != 1 || results[0].SessionID != "web-session" {
		t.Fatalf("web category results = %#v, want only web-session", results)
	}

	results, err = store.Search(ctx, SearchOptions{Query: "shared needle", Limit: 5, Categories: []string{"web"}, Archived: true})
	must.NoErr(t, err, "Search web include archived")
	if len(results) != 2 {
		t.Fatalf("web include archived len = %d, want 2", len(results))
	}
	ids := []string{results[0].SessionID, results[1].SessionID}
	sort.Strings(ids)
	if ids[0] != "archived-web-session" || ids[1] != "web-session" {
		t.Fatalf("web include archived ids = %v, want [archived-web-session web-session]", ids)
	}
}

func TestSQLiteStorePersistsDeveloperMessages(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	msg := NewMessage(sess.ID, core.Message{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "Be concise"}}}, -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, msg), "AddMessage developer")

	msgs, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages")
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	if msgs[0].Role != core.RoleDeveloper {
		t.Fatalf("message role = %q, want %q", msgs[0].Role, core.RoleDeveloper)
	}
}

func TestSQLiteStorePersistsEventMessages(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	marker := core.ModelSwapEventMessage(core.ModelSwapMarker{FromProvider: "old", FromModel: "a", ToProvider: "new", ToModel: "b", Status: "succeeded", Strategy: "naive"})
	msg := NewMessage(sess.ID, marker, -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, msg), "AddMessage event")

	msgs, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages")
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	if msgs[0].Role != core.RoleEvent {
		t.Fatalf("message role = %q, want %q", msgs[0].Role, core.RoleEvent)
	}
	if parsed, ok := core.ParseModelSwapMarker(msgs[0].ToLLMMessage()); !ok || parsed.Status != "succeeded" {
		t.Fatalf("failed to parse persisted model-swap marker: ok=%v parsed=%#v", ok, parsed)
	}
}

func TestSQLiteStoreAddMessageBumpsLastMessageAt(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	userTime := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)
	userMsg := NewMessage(sess.ID, core.Message{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartText, Text: "hi"}}}, -1)
	userMsg.CreatedAt = userTime
	must.NoErr(t, store.AddMessage(ctx, sess.ID, userMsg), "AddMessage user")

	summaries, err := store.List(ctx, ListOptions{Limit: 5})
	must.NoErr(t, err, "List after user msg")
	if len(summaries) != 1 {
		t.Fatalf("expected 1 summary, got %d", len(summaries))
	}
	if !summaries[0].LastMessageAt.Equal(userTime) {
		t.Fatalf("LastMessageAt after user msg = %v, want %v", summaries[0].LastMessageAt, userTime)
	}
	if summaries[0].MessageCount != 1 {
		t.Fatalf("MessageCount after user msg = %d, want 1", summaries[0].MessageCount)
	}

	assistantTime := userTime.Add(10 * time.Second)
	assistantMsg := NewMessage(sess.ID, core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartText, Text: "hello"}}}, -1)
	assistantMsg.CreatedAt = assistantTime
	must.NoErr(t, store.AddMessage(ctx, sess.ID, assistantMsg), "AddMessage assistant")

	summaries, err = store.List(ctx, ListOptions{Limit: 5})
	must.NoErr(t, err, "List after assistant msg")
	if !summaries[0].LastMessageAt.Equal(assistantTime) {
		t.Fatalf("LastMessageAt after assistant msg = %v, want %v", summaries[0].LastMessageAt, assistantTime)
	}
	if summaries[0].MessageCount != 2 {
		t.Fatalf("MessageCount after assistant msg = %d, want 2", summaries[0].MessageCount)
	}

	// Tool/developer/system messages must not bump last_message_at; user and
	// assistant role rows retain the historical activity-sort behavior.
	nonVisibleTime := assistantTime.Add(1 * time.Hour)
	toolMsg := NewMessage(sess.ID, core.Message{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartText, Text: "ignored"}}}, -1)
	toolMsg.CreatedAt = nonVisibleTime
	must.NoErr(t, store.AddMessage(ctx, sess.ID, toolMsg), "AddMessage tool")
	devMsg := NewMessage(sess.ID, core.Message{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "ignored"}}}, -1)
	devMsg.CreatedAt = nonVisibleTime.Add(1 * time.Second)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, devMsg), "AddMessage developer")
	systemMsg := NewMessage(sess.ID, core.Message{Role: core.RoleSystem, Parts: []core.Part{{Type: core.PartText, Text: "ignored"}}}, -1)
	systemMsg.CreatedAt = nonVisibleTime.Add(2 * time.Second)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, systemMsg), "AddMessage system")

	summaries, err = store.List(ctx, ListOptions{Limit: 5})
	must.NoErr(t, err, "List after non-visible msgs")
	if !summaries[0].LastMessageAt.Equal(assistantTime) {
		t.Fatalf("LastMessageAt should not move for non-visible roles: got %v, want %v", summaries[0].LastMessageAt, assistantTime)
	}
	if summaries[0].MessageCount != 2 {
		t.Fatalf("MessageCount after non-visible msgs = %d, want 2", summaries[0].MessageCount)
	}
}

func TestSQLiteStoreMigration20BackfillsLastMessageAt(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sessions.db")

	db, err := sql.Open("sqlite", dbPath)
	must.NoErr(t, err, "open seed database")
	_, err = db.Exec(`
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			number INTEGER,
			name TEXT,
			summary TEXT,
			generated_short_title TEXT,
			generated_long_title TEXT,
			title_source TEXT,
			title_generated_at TIMESTAMP,
			title_basis_msg_seq INTEGER DEFAULT 0,
			title_skipped_at TIMESTAMP,
			provider TEXT NOT NULL,
			provider_key TEXT,
			model TEXT NOT NULL,
			mode TEXT DEFAULT 'chat',
			origin TEXT DEFAULT 'tui',
			agent TEXT,
			cwd TEXT,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			archived BOOLEAN DEFAULT FALSE,
			pinned BOOLEAN DEFAULT FALSE,
			parent_id TEXT REFERENCES sessions(id),
			search BOOLEAN DEFAULT FALSE,
			tools TEXT,
			mcp TEXT,
			user_turns INTEGER DEFAULT 0,
			llm_turns INTEGER DEFAULT 0,
			tool_calls INTEGER DEFAULT 0,
			input_tokens INTEGER DEFAULT 0,
			cached_input_tokens INTEGER DEFAULT 0,
			cache_write_tokens INTEGER DEFAULT 0,
			output_tokens INTEGER DEFAULT 0,
			last_total_tokens INTEGER DEFAULT 0,
			last_message_count INTEGER DEFAULT 0,
			status TEXT DEFAULT 'active',
			tags TEXT,
			compaction_seq INTEGER DEFAULT -1,
			last_user_message_at TIMESTAMP,
			reasoning_effort TEXT
		);
		CREATE TABLE messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			role TEXT NOT NULL CHECK (role IN ('user', 'assistant', 'system', 'tool', 'developer')),
			parts TEXT NOT NULL,
			text_content TEXT,
			duration_ms INTEGER,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			sequence INTEGER NOT NULL
		);
		CREATE TABLE schema_version (version INTEGER NOT NULL);
		INSERT INTO schema_version(version) VALUES (19);
		INSERT INTO sessions (id, name, summary, provider, model, created_at, updated_at)
			VALUES ('sess1', '', '', 'test', 'test-model', '2024-01-01 00:00:00', '2024-01-01 00:00:00');
		INSERT INTO messages (session_id, role, parts, text_content, created_at, sequence)
			VALUES ('sess1', 'user', '[]', 'hi', '2024-01-01 00:00:00', 0);
		INSERT INTO messages (session_id, role, parts, text_content, created_at, sequence)
			VALUES ('sess1', 'assistant', '[]', 'hello', '2024-01-02 00:00:00', 1);
		INSERT INTO messages (session_id, role, parts, text_content, created_at, sequence)
			VALUES ('sess1', 'tool', '[]', 'tool result', '2024-01-03 00:00:00', 2);
		INSERT INTO messages (session_id, role, parts, text_content, created_at, sequence)
			VALUES ('sess1', 'developer', '[]', 'dev note', '2024-01-04 00:00:00', 3);
	`)
	must.NoErr(t, err, "seed schema")
	must.NoErr(t, db.Close(), "close seed database")

	store := openTestStore(t, dbPath)

	summaries, err := store.List(context.Background(), ListOptions{Limit: 5})
	must.NoErr(t, err, "List")
	if len(summaries) != 1 {
		t.Fatalf("expected 1 summary, got %d", len(summaries))
	}
	wantYear := 2024
	if summaries[0].LastMessageAt.Year() != wantYear {
		t.Fatalf("LastMessageAt = %v, want year %d", summaries[0].LastMessageAt, wantYear)
	}
	if summaries[0].LastMessageAt.Day() != 2 {
		t.Fatalf("LastMessageAt day = %d, want 2 (assistant message)", summaries[0].LastMessageAt.Day())
	}
	if summaries[0].MessageCount != 2 {
		t.Fatalf("MessageCount = %d, want 2 after migration backfill", summaries[0].MessageCount)
	}
}

func TestSQLiteStoreMigratesMessagesTableToAllowDeveloperRole(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sessions.db")

	db, err := sql.Open("sqlite", dbPath)
	must.NoErr(t, err, "open seed database")
	_, err = db.Exec(`
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			number INTEGER,
			name TEXT,
			summary TEXT,
			generated_short_title TEXT,
			generated_long_title TEXT,
			title_source TEXT,
			title_generated_at TIMESTAMP,
			title_basis_msg_seq INTEGER DEFAULT 0,
			title_skipped_at TIMESTAMP,
			provider TEXT NOT NULL,
			provider_key TEXT,
			model TEXT NOT NULL,
			mode TEXT DEFAULT 'chat',
			origin TEXT DEFAULT 'tui',
			agent TEXT,
			cwd TEXT,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			archived BOOLEAN DEFAULT FALSE,
			pinned BOOLEAN DEFAULT FALSE,
			parent_id TEXT REFERENCES sessions(id),
			search BOOLEAN DEFAULT FALSE,
			tools TEXT,
			mcp TEXT,
			user_turns INTEGER DEFAULT 0,
			llm_turns INTEGER DEFAULT 0,
			tool_calls INTEGER DEFAULT 0,
			input_tokens INTEGER DEFAULT 0,
			cached_input_tokens INTEGER DEFAULT 0,
			cache_write_tokens INTEGER DEFAULT 0,
			output_tokens INTEGER DEFAULT 0,
			status TEXT DEFAULT 'active',
			tags TEXT,
			compaction_seq INTEGER DEFAULT -1,
			last_user_message_at TIMESTAMP,
			last_message_at TIMESTAMP
		);
		CREATE UNIQUE INDEX idx_sessions_number ON sessions(number);
		CREATE INDEX idx_sessions_updated_at ON sessions(updated_at DESC);
		CREATE INDEX idx_sessions_mode ON sessions(mode);
		CREATE INDEX idx_sessions_origin ON sessions(origin);
		CREATE INDEX idx_sessions_pinned ON sessions(pinned);
		CREATE INDEX idx_sessions_last_user_msg ON sessions(last_user_message_at DESC);
		CREATE INDEX idx_sessions_last_message ON sessions(last_message_at DESC);
		CREATE TABLE messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			role TEXT NOT NULL CHECK (role IN ('user', 'assistant', 'system', 'tool')),
			parts TEXT NOT NULL,
			text_content TEXT,
			duration_ms INTEGER,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			sequence INTEGER NOT NULL
		);
		CREATE INDEX idx_messages_session_id ON messages(session_id, sequence);
		CREATE UNIQUE INDEX idx_messages_session_sequence ON messages(session_id, sequence);
		CREATE VIRTUAL TABLE messages_fts USING fts5(
			text_content,
			content='messages',
			content_rowid='id'
		);
		CREATE TRIGGER messages_ai AFTER INSERT ON messages BEGIN
			INSERT INTO messages_fts(rowid, text_content) VALUES (new.id, new.text_content);
		END;
		CREATE TRIGGER messages_ad AFTER DELETE ON messages BEGIN
			INSERT INTO messages_fts(messages_fts, rowid, text_content) VALUES ('delete', old.id, old.text_content);
		END;
		CREATE TRIGGER messages_au AFTER UPDATE ON messages BEGIN
			INSERT INTO messages_fts(messages_fts, rowid, text_content) VALUES ('delete', old.id, old.text_content);
			INSERT INTO messages_fts(rowid, text_content) VALUES (new.id, new.text_content);
		END;
		CREATE TABLE schema_version (version INTEGER NOT NULL);
		INSERT INTO schema_version(version) VALUES (16);
	`)
	must.NoErr(t, err, "seed schema")
	must.NoErr(t, db.Close(), "close seed database")

	store := openTestStore(t, dbPath)

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	msg := NewMessage(sess.ID, core.Message{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "Be concise"}}}, -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, msg), "AddMessage developer after migration")
}

func TestSQLiteStoreGeneratedTitleRoundTrip(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	sess := &Session{
		ID:                  NewID(),
		Provider:            "test",
		Model:               "test-model",
		Mode:                ModeChat,
		Summary:             "very long first prompt",
		GeneratedShortTitle: "Fixing weird docs homepage",
		GeneratedLongTitle:  "Cleaning docs homepage and removing confusing front-page sections",
		TitleSource:         TitleSourceGenerated,
		TitleGeneratedAt:    now,
		TitleBasisMsgSeq:    7,
	}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	loaded, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get")
	if loaded.GeneratedShortTitle != sess.GeneratedShortTitle {
		t.Fatalf("GeneratedShortTitle = %q", loaded.GeneratedShortTitle)
	}
	if loaded.GeneratedLongTitle != sess.GeneratedLongTitle {
		t.Fatalf("GeneratedLongTitle = %q", loaded.GeneratedLongTitle)
	}
	if loaded.TitleSource != TitleSourceGenerated {
		t.Fatalf("TitleSource = %q", loaded.TitleSource)
	}
	if loaded.TitleBasisMsgSeq != 7 {
		t.Fatalf("TitleBasisMsgSeq = %d", loaded.TitleBasisMsgSeq)
	}
	if loaded.TitleGeneratedAt.IsZero() {
		t.Fatal("TitleGeneratedAt should be set")
	}

	summaries, err := store.List(ctx, ListOptions{Limit: 5})
	must.NoErr(t, err, "List")
	if len(summaries) != 1 {
		t.Fatalf("expected 1 summary, got %d", len(summaries))
	}
	if summaries[0].PreferredShortTitle() != sess.GeneratedShortTitle {
		t.Fatalf("PreferredShortTitle() = %q", summaries[0].PreferredShortTitle())
	}
}

func TestSQLiteStoreUpdateGeneratedTitleDoesNotClobberMetadata(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{
		ID:        NewID(),
		Provider:  "test",
		Model:     "test-model",
		Mode:      ModeChat,
		Summary:   "original summary",
		Status:    StatusActive,
		Pinned:    true,
		Tags:      "important",
		Search:    true,
		Tools:     "read_file",
		CreatedAt: time.Now().Add(-time.Minute),
		UpdatedAt: time.Now().Add(-time.Minute),
	}
	must.NoErr(t, store.Create(ctx, sess), "Create")
	must.NoErr(t, store.UpdateStatus(ctx, sess.ID, StatusInterrupted), "UpdateStatus")

	generatedAt := time.Now().UTC().Truncate(time.Second)
	must.NoErr(t, store.UpdateGeneratedTitle(ctx, sess.ID, "Fix Ctrl C", "Fixing Ctrl C exit confirmation", generatedAt, 4), "UpdateGeneratedTitle")

	loaded, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get")
	if loaded.GeneratedShortTitle != "Fix Ctrl C" || loaded.GeneratedLongTitle != "Fixing Ctrl C exit confirmation" {
		t.Fatalf("generated titles = %q/%q", loaded.GeneratedShortTitle, loaded.GeneratedLongTitle)
	}
	if loaded.TitleSource != TitleSourceGenerated || loaded.TitleBasisMsgSeq != 4 || loaded.TitleGeneratedAt.IsZero() {
		t.Fatalf("title metadata not persisted: source=%q seq=%d at=%v", loaded.TitleSource, loaded.TitleBasisMsgSeq, loaded.TitleGeneratedAt)
	}
	if loaded.Status != StatusInterrupted {
		t.Fatalf("Status = %q, want %q", loaded.Status, StatusInterrupted)
	}
	if !loaded.Pinned || loaded.Tags != "important" || !loaded.Search || loaded.Tools != "read_file" || loaded.Summary != "original summary" {
		t.Fatalf("metadata clobbered: %#v", loaded)
	}
}

func TestSQLiteStoreUpdateGeneratedTitleReturnsErrNotFound(t *testing.T) {
	store, err := NewSQLiteStore(Config{Enabled: true, Path: ":memory:"})
	must.NoErr(t, err, "failed to create sqlite store")
	defer store.Close()

	err = store.UpdateGeneratedTitle(context.Background(), "missing-session", "Short", "Long", time.Now(), 1)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateGeneratedTitle missing session: got %v, want ErrNotFound", err)
	}
}

func TestSQLiteStoreSessionOriginRoundTripAndFiltering(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	sessions := []*Session{
		{
			ID:        NewID(),
			Provider:  "test",
			Model:     "test-model",
			Mode:      ModeChat,
			Origin:    OriginTUI,
			Pinned:    true,
			Summary:   "tui chat",
			CreatedAt: now,
			UpdatedAt: now,
		},
		{
			ID:        NewID(),
			Provider:  "test",
			Model:     "test-model",
			Mode:      ModeChat,
			Origin:    OriginWeb,
			Summary:   "web chat",
			CreatedAt: now.Add(time.Second),
			UpdatedAt: now.Add(time.Second),
		},
		{
			ID:        NewID(),
			Provider:  "test",
			Model:     "test-model",
			Mode:      ModeAsk,
			Origin:    OriginTUI,
			Summary:   "ask session",
			CreatedAt: now.Add(2 * time.Second),
			UpdatedAt: now.Add(2 * time.Second),
		},
	}
	for _, sess := range sessions {
		if err := store.Create(ctx, sess); err != nil {
			t.Fatalf("Create(%s): %v", sess.Summary, err)
		}
	}

	loaded, err := store.Get(ctx, sessions[1].ID)
	must.NoErr(t, err, "Get")
	if loaded.Origin != OriginWeb {
		t.Fatalf("Origin = %q, want %q", loaded.Origin, OriginWeb)
	}
	if !sessions[0].Pinned {
		t.Fatal("expected first fixture to be pinned")
	}

	loadedPinned, err := store.Get(ctx, sessions[0].ID)
	must.NoErr(t, err, "Get pinned")
	if !loadedPinned.Pinned {
		t.Fatal("Pinned = false, want true")
	}

	summaries, err := store.List(ctx, ListOptions{
		Limit:      10,
		Categories: []string{"chat", "web"},
	})
	must.NoErr(t, err, "List")
	if len(summaries) != 2 {
		t.Fatalf("summary count = %d, want 2", len(summaries))
	}
	if summaries[0].ID != sessions[0].ID {
		t.Fatalf("first summary = %q, want pinned session %q", summaries[0].ID, sessions[0].ID)
	}
	if !summaries[0].Pinned {
		t.Fatal("first summary Pinned = false, want true")
	}
	for _, sum := range summaries {
		if sum.Mode == ModeAsk {
			t.Fatalf("unexpected ask session in filtered results: %+v", sum)
		}
	}
}

func TestSQLiteStoreUpdateMetricsIncludesCachedTokens(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{
		ID:        NewID(),
		Provider:  "ChatGPT (gpt-5.2-codex)",
		Model:     "gpt-5.2-codex",
		Mode:      ModeChat,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	must.NoErr(t, store.Create(ctx, sess), "failed to create session")

	// Turn 1: 1000 input, 250 output, 700 cache read, 500 cache write
	must.NoErr(t, store.UpdateMetrics(ctx, sess.ID, 2, 3, 1000, 250, 700, 500), "failed to update session metrics")

	loaded, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err, "failed to load session")
	if loaded == nil {
		t.Fatal("expected session to exist")
	}

	if loaded.LLMTurns != 2 {
		t.Errorf("expected llm_turns=2, got %d", loaded.LLMTurns)
	}
	if loaded.ToolCalls != 3 {
		t.Errorf("expected tool_calls=3, got %d", loaded.ToolCalls)
	}
	if loaded.InputTokens != 1000 {
		t.Errorf("expected input_tokens=1000, got %d", loaded.InputTokens)
	}
	if loaded.OutputTokens != 250 {
		t.Errorf("expected output_tokens=250, got %d", loaded.OutputTokens)
	}
	if loaded.CachedInputTokens != 700 {
		t.Errorf("expected cached_input_tokens=700, got %d", loaded.CachedInputTokens)
	}
	if loaded.CacheWriteTokens != 500 {
		t.Errorf("expected cache_write_tokens=500, got %d", loaded.CacheWriteTokens)
	}

	// Turn 2: verify accumulation
	must.NoErr(t, store.UpdateMetrics(ctx, sess.ID, 1, 2, 50, 100, 1200, 50), "failed to update session metrics (turn 2)")
	must.NoErr(t, store.UpdateContextEstimate(ctx, sess.ID, 127_637, 42, 0), "failed to update context estimate")
	loaded2, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err, "failed to load session after turn 2")
	if loaded2.InputTokens != 1050 {
		t.Errorf("expected input_tokens=1050 after accumulation, got %d", loaded2.InputTokens)
	}
	if loaded2.CachedInputTokens != 1900 {
		t.Errorf("expected cached_input_tokens=1900 after accumulation, got %d", loaded2.CachedInputTokens)
	}
	if loaded2.CacheWriteTokens != 550 {
		t.Errorf("expected cache_write_tokens=550 after accumulation, got %d", loaded2.CacheWriteTokens)
	}
	if loaded2.OutputTokens != 350 {
		t.Errorf("expected output_tokens=350 after accumulation, got %d", loaded2.OutputTokens)
	}
	if loaded2.LastTotalTokens != 127_637 {
		t.Errorf("expected last_total_tokens=127637 after update, got %d", loaded2.LastTotalTokens)
	}
	if loaded2.LastMessageCount != 42 {
		t.Errorf("expected last_message_count=42 after update, got %d", loaded2.LastMessageCount)
	}

	summaries, err := store.List(ctx, ListOptions{Limit: 10})
	must.NoErr(t, err, "failed to list sessions")
	if len(summaries) != 1 {
		t.Fatalf("expected 1 session summary, got %d", len(summaries))
	}
	if summaries[0].CachedInputTokens != 1900 {
		t.Errorf("expected summary cached_input_tokens=1900, got %d", summaries[0].CachedInputTokens)
	}
	if summaries[0].CacheWriteTokens != 550 {
		t.Errorf("expected summary cache_write_tokens=550, got %d", summaries[0].CacheWriteTokens)
	}
}

func TestUpdateDoesNotClearNamedAgentFromStaleSnapshot(t *testing.T) {
	store := openTestStore(t, ":memory:")
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess))
	stale, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err)
	current, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err)
	current.Agent = "developer"
	must.NoErr(t, store.Update(ctx, current))

	stale.Summary = "unrelated stale metadata update"
	must.NoErr(t, store.Update(ctx, stale))
	got, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err)
	if got.Agent != "developer" {
		t.Fatalf("agent = %q, want developer", got.Agent)
	}
	if got.Summary != stale.Summary {
		t.Fatalf("summary = %q, want %q", got.Summary, stale.Summary)
	}
}

func TestUpdateDoesNotClobberTokenMetrics(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{
		ID:       NewID(),
		Provider: "test",
		Model:    "test-model",
		Mode:     ModeChat,
	}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	// Accumulate metrics via UpdateMetrics
	must.NoErr(t, store.UpdateMetrics(ctx, sess.ID, 3, 5, 1000, 250, 700, 500), "UpdateMetrics")
	must.NoErr(t, store.UpdateContextEstimate(ctx, sess.ID, 127_637, 42, 0), "UpdateContextEstimate")

	// Now call Update to change metadata (e.g. summary).
	// The in-memory sess still has zero token counts — this must NOT reset the DB.
	sess.Summary = "updated summary"
	must.NoErr(t, store.Update(ctx, sess), "Update")

	reloaded, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get")
	if reloaded.Summary != "updated summary" {
		t.Errorf("expected summary=%q, got %q", "updated summary", reloaded.Summary)
	}
	if reloaded.InputTokens != 1000 {
		t.Errorf("Update clobbered input_tokens: expected 1000, got %d", reloaded.InputTokens)
	}
	if reloaded.CachedInputTokens != 700 {
		t.Errorf("Update clobbered cached_input_tokens: expected 700, got %d", reloaded.CachedInputTokens)
	}
	if reloaded.CacheWriteTokens != 500 {
		t.Errorf("Update clobbered cache_write_tokens: expected 500, got %d", reloaded.CacheWriteTokens)
	}
	if reloaded.OutputTokens != 250 {
		t.Errorf("Update clobbered output_tokens: expected 250, got %d", reloaded.OutputTokens)
	}
	if reloaded.LastTotalTokens != 127_637 {
		t.Errorf("Update clobbered last_total_tokens: expected 127637, got %d", reloaded.LastTotalTokens)
	}
	if reloaded.LastMessageCount != 42 {
		t.Errorf("Update clobbered last_message_count: expected 42, got %d", reloaded.LastMessageCount)
	}
	if reloaded.LLMTurns != 3 {
		t.Errorf("Update clobbered llm_turns: expected 3, got %d", reloaded.LLMTurns)
	}
	if reloaded.ToolCalls != 5 {
		t.Errorf("Update clobbered tool_calls: expected 5, got %d", reloaded.ToolCalls)
	}
}

func TestUpdateDoesNotClobberUserTurns(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{
		ID:       NewID(),
		Provider: "test",
		Model:    "test-model",
		Mode:     ModeChat,
	}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	must.NoErr(t, store.IncrementUserTurns(ctx, sess.ID), "IncrementUserTurns")

	// The in-memory sess still has zero user turns — Update must not write that stale value back.
	sess.Summary = "updated summary"
	must.NoErr(t, store.Update(ctx, sess), "Update")

	reloaded, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get")
	if reloaded.Summary != "updated summary" {
		t.Errorf("expected summary=%q, got %q", "updated summary", reloaded.Summary)
	}
	if reloaded.UserTurns != 1 {
		t.Errorf("Update clobbered user_turns: expected 1, got %d", reloaded.UserTurns)
	}
}

func TestSQLiteStoreCreatesMessagesSessionRoleIndex(t *testing.T) {
	store := openTestStore(t, ":memory:")

	rows, err := store.db.Query(`PRAGMA index_list(messages)`)
	must.NoErr(t, err, "PRAGMA index_list(messages)")
	defer rows.Close()

	for rows.Next() {
		var seq int
		var name string
		var unique int
		var origin string
		var partial int
		must.NoErr(t, rows.Scan(&seq, &name, &unique, &origin, &partial), "scan index_list row")
		if name == "idx_messages_session_role" {
			return
		}
	}
	must.NoErr(t, rows.Err(), "iterate index_list")
	t.Fatal("idx_messages_session_role index was not created")
}

func TestSQLiteStoreCustomPath(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "custom", "sessions.db")

	store, err := NewSQLiteStore(Config{
		Enabled: true,
		Path:    dbPath,
	})
	must.NoErr(t, err, "failed to create sqlite store with custom path")
	defer store.Close()

	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("expected database file at %q: %v", dbPath, err)
	}
}

func TestSQLiteStoreProviderStateRoundTrip(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "Claude CLI", ProviderKey: "claude-bin", Model: "sonnet", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	initial := []byte(`{"session_id":"claude-1","messages_sent":3}`)
	must.NoErr(t, store.SaveProviderState(ctx, sess.ID, "claude-bin", initial), "SaveProviderState initial")
	loaded, err := store.LoadProviderState(ctx, sess.ID, "claude-bin")
	must.NoErr(t, err, "LoadProviderState initial")
	if string(loaded) != string(initial) {
		t.Fatalf("provider state = %s, want %s", loaded, initial)
	}

	updated := []byte(`{"session_id":"claude-2","messages_sent":8}`)
	must.NoErr(t, store.SaveProviderState(ctx, sess.ID, "claude-bin", updated), "SaveProviderState update")
	loaded, err = store.LoadProviderState(ctx, sess.ID, "claude-bin")
	must.NoErr(t, err, "LoadProviderState update")
	if string(loaded) != string(updated) {
		t.Fatalf("updated provider state = %s, want %s", loaded, updated)
	}

	if other, err := store.LoadProviderState(ctx, sess.ID, "openai"); err != nil {
		t.Fatalf("LoadProviderState other provider: %v", err)
	} else if len(other) != 0 {
		t.Fatalf("other provider state = %s, want empty", other)
	}

	must.NoErr(t, store.DeleteProviderState(ctx, sess.ID, "claude-bin"), "DeleteProviderState")
	loaded, err = store.LoadProviderState(ctx, sess.ID, "claude-bin")
	must.NoErr(t, err, "LoadProviderState after delete")
	if len(loaded) != 0 {
		t.Fatalf("provider state after delete = %s, want empty", loaded)
	}
}

func TestSQLiteStoreProviderKeyRoundTrip(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{
		ID:          NewID(),
		Provider:    "OpenAI (gpt-5)",
		ProviderKey: "openai",
		Model:       "gpt-5",
		Mode:        ModeChat,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	must.NoErr(t, store.Create(ctx, sess), "failed to create session")

	loaded, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err, "failed to load session")
	if loaded == nil {
		t.Fatal("expected session to exist")
	}
	if loaded.ProviderKey != "openai" {
		t.Fatalf("expected provider_key %q, got %q", "openai", loaded.ProviderKey)
	}

	loaded.ProviderKey = "chatgpt"
	must.NoErr(t, store.Update(ctx, loaded), "failed to update session")

	reloaded, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err, "failed to reload session")
	if reloaded.ProviderKey != "chatgpt" {
		t.Fatalf("expected updated provider_key %q, got %q", "chatgpt", reloaded.ProviderKey)
	}
}

func TestSQLiteStoreMigratesProviderKeyColumn(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "sessions-v7.db")

	db, err := sql.Open("sqlite", dbPath)
	must.NoErr(t, err, "failed to open seed database")
	seedSQL := `
CREATE TABLE sessions (
    id TEXT PRIMARY KEY,
    number INTEGER,
    name TEXT,
    summary TEXT,
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    mode TEXT DEFAULT 'chat',
    agent TEXT,
    cwd TEXT,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    archived BOOLEAN DEFAULT FALSE,
    parent_id TEXT REFERENCES sessions(id),
    search BOOLEAN DEFAULT FALSE,
    tools TEXT,
    mcp TEXT,
    user_turns INTEGER DEFAULT 0,
    llm_turns INTEGER DEFAULT 0,
    tool_calls INTEGER DEFAULT 0,
    input_tokens INTEGER DEFAULT 0,
    cached_input_tokens INTEGER DEFAULT 0,
    output_tokens INTEGER DEFAULT 0,
    status TEXT DEFAULT 'active',
    tags TEXT
);
CREATE TABLE messages (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    role TEXT NOT NULL CHECK (role IN ('user', 'assistant', 'system', 'tool')),
    parts TEXT NOT NULL,
    text_content TEXT,
    duration_ms INTEGER,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    sequence INTEGER NOT NULL
);
CREATE TABLE schema_version (version INTEGER NOT NULL);
INSERT INTO schema_version(version) VALUES (7);
`
	if _, err := db.Exec(seedSQL); err != nil {
		db.Close()
		t.Fatalf("failed to seed v7 schema: %v", err)
	}
	must.NoErr(t, db.Close(), "failed to close seed database")

	store := openTestStore(t, dbPath)

	// Verify migration added provider_key.
	rows, err := store.db.Query(`PRAGMA table_info(sessions)`)
	must.NoErr(t, err, "failed to inspect sessions table")

	var hasProviderKey bool
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			_ = rows.Close()
			t.Fatalf("failed to scan table info: %v", err)
		}
		if name == "provider_key" {
			hasProviderKey = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		t.Fatalf("failed iterating table info: %v", err)
	}
	must.NoErr(t, rows.Close(), "failed closing table info rows")
	if !hasProviderKey {
		t.Fatal("expected provider_key column after migration")
	}

	var providerStateTables int
	must.NoErr(t, store.db.QueryRow(`
		SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name = 'session_provider_state'
	`).Scan(&providerStateTables), "failed to inspect session_provider_state table")
	if providerStateTables != 1 {
		t.Fatalf("session_provider_state table count = %d, want 1", providerStateTables)
	}
}

func TestReadOnlyOldDBWithoutCompactionSeq(t *testing.T) {
	// Simulate an old database that doesn't have the compaction_seq column.
	// A read-only store should still be able to read sessions from it.
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	// Create DB with old schema (no compaction_seq)
	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)")
	must.NoErr(t, err, "open db")
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS sessions (
			id TEXT PRIMARY KEY,
			number INTEGER,
			name TEXT,
			summary TEXT,
			provider TEXT NOT NULL,
			provider_key TEXT,
			model TEXT NOT NULL,
			mode TEXT DEFAULT 'chat',
			agent TEXT,
			cwd TEXT,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			archived BOOLEAN DEFAULT FALSE,
			parent_id TEXT REFERENCES sessions(id),
			search BOOLEAN DEFAULT FALSE,
			tools TEXT,
			mcp TEXT,
			user_turns INTEGER DEFAULT 0,
			llm_turns INTEGER DEFAULT 0,
			tool_calls INTEGER DEFAULT 0,
			input_tokens INTEGER DEFAULT 0,
			cached_input_tokens INTEGER DEFAULT 0,
			output_tokens INTEGER DEFAULT 0,
			status TEXT DEFAULT 'active',
			tags TEXT
		);
		CREATE TABLE IF NOT EXISTS metadata (key TEXT PRIMARY KEY, value TEXT);
	`)
	must.NoErr(t, err, "create schema")

	// Insert a test session
	_, err = db.Exec(`
		INSERT INTO sessions (id, number, name, summary, provider, model, created_at, updated_at)
		VALUES ('test-id-123', 1, 'test session', 'summary', 'openai', 'gpt-5', datetime('now'), datetime('now'))
	`)
	must.NoErr(t, err, "insert session")
	db.Close()

	// Open in read-only mode (skips migrations)
	store, err := NewSQLiteStore(Config{
		Path:     dbPath,
		ReadOnly: true,
	})
	must.NoErr(t, err, "open read-only store")
	defer store.Close()

	if store.hasCompactionSeq {
		t.Error("old DB should not have compaction_seq")
	}

	ctx := context.Background()

	// Get should work and default CompactionSeq to -1
	sess, err := store.Get(ctx, "test-id-123")
	must.NoErr(t, err, "Get failed on old DB")
	if sess == nil {
		t.Fatal("expected session, got nil")
	}
	if sess.CompactionSeq != -1 {
		t.Errorf("CompactionSeq = %d, want -1 (default for missing column)", sess.CompactionSeq)
	}

	// GetByNumber should also work
	sess, err = store.GetByNumber(ctx, 1)
	must.NoErr(t, err, "GetByNumber failed on old DB")
	if sess == nil {
		t.Fatal("expected session from GetByNumber, got nil")
	}
	if sess.CompactionSeq != -1 {
		t.Errorf("CompactionSeq = %d, want -1", sess.CompactionSeq)
	}
	listed, err := store.List(ctx, ListOptions{})
	if err != nil || len(listed) != 1 || listed[0].ProjectID != "" {
		t.Fatalf("List on pre-project read-only DB = %#v, %v", listed, err)
	}
	if _, ok := AsProjectStore(store); ok {
		t.Fatal("pre-project read-only DB falsely advertises ProjectStore")
	}
}

func TestSQLiteStoreCompactMessagesIncrementsCompactionCount(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")
	must.NoErr(t, store.AddMessage(ctx, sess.ID, &Message{Role: core.RoleUser, TextContent: "hello"}), "AddMessage")

	must.NoErr(t, store.CompactMessages(ctx, sess.ID, []Message{{Role: core.RoleAssistant, TextContent: "summary one"}}), "CompactMessages #1")
	got, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get after #1")
	if got.CompactionCount != 1 || got.CompactionSeq != 1 {
		t.Fatalf("after #1 count/seq = %d/%d, want 1/1", got.CompactionCount, got.CompactionSeq)
	}

	must.NoErr(t, store.CompactMessages(ctx, sess.ID, []Message{{Role: core.RoleAssistant, TextContent: "summary two"}}), "CompactMessages #2")
	got, err = store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get after #2")
	if got.CompactionCount != 2 || got.CompactionSeq != 2 {
		t.Fatalf("after #2 count/seq = %d/%d, want 2/2", got.CompactionCount, got.CompactionSeq)
	}
}

func TestSQLiteStoreMigratesCompactionCountColumn(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", dbPath)
	must.NoErr(t, err, "sql.Open")
	_, err = db.Exec(`
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			number INTEGER,
			name TEXT,
			summary TEXT,
			provider TEXT NOT NULL,
			provider_key TEXT,
			model TEXT NOT NULL,
			mode TEXT DEFAULT 'chat',
			agent TEXT,
			cwd TEXT,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			archived BOOLEAN DEFAULT FALSE,
			parent_id TEXT,
			search BOOLEAN DEFAULT FALSE,
			tools TEXT,
			mcp TEXT,
			user_turns INTEGER DEFAULT 0,
			llm_turns INTEGER DEFAULT 0,
			tool_calls INTEGER DEFAULT 0,
			input_tokens INTEGER DEFAULT 0,
			cached_input_tokens INTEGER DEFAULT 0,
			cache_write_tokens INTEGER DEFAULT 0,
			output_tokens INTEGER DEFAULT 0,
			last_total_tokens INTEGER DEFAULT 0,
			last_message_count INTEGER DEFAULT 0,
			status TEXT DEFAULT 'active',
			tags TEXT,
			compaction_seq INTEGER DEFAULT -1
		);
		CREATE TABLE messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			role TEXT NOT NULL,
			parts TEXT NOT NULL,
			text_content TEXT,
			duration_ms INTEGER,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			sequence INTEGER NOT NULL
		);
		CREATE TABLE metadata (key TEXT PRIMARY KEY, value TEXT);
		PRAGMA user_version = 22;
	`)
	if err != nil {
		db.Close()
		t.Fatalf("create old schema: %v", err)
	}
	db.Close()

	store := openTestStore(t, dbPath)
	if !store.hasCompactionCount {
		t.Fatal("expected migrated store to detect compaction_count")
	}
	var count int
	must.NoErr(t, store.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('sessions') WHERE name = 'compaction_count'").Scan(&count), "query table info")
	if count != 1 {
		t.Fatalf("compaction_count column count = %d, want 1", count)
	}
	must.NoErr(t, store.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('messages') WHERE name = 'turn_index'").Scan(&count), "query message table info")
	if count != 1 {
		t.Fatalf("turn_index column count = %d, want 1", count)
	}
}

func TestSQLiteStoreAddMessageConcurrentAutoSequence(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	const n = 64
	errCh := make(chan error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		i := i
		go func() {
			<-start
			msg := NewMessage(sess.ID, core.UserText(fmt.Sprintf("msg-%02d", i)), -1)
			errCh <- store.AddMessage(ctx, sess.ID, msg)
		}()
	}
	close(start)
	for i := 0; i < n; i++ {
		must.NoErr(t, <-errCh, "AddMessage concurrent")
	}

	msgs, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages")
	if len(msgs) != n {
		t.Fatalf("got %d messages, want %d", len(msgs), n)
	}
	for i, msg := range msgs {
		if msg.Sequence != i {
			t.Fatalf("message %d sequence = %d, want %d", i, msg.Sequence, i)
		}
	}
}

func TestSQLiteStoreSidebarListUsesActivityIndexes(t *testing.T) {
	store := openTestStore(t, ":memory:")

	// Use List's own ORDER BY so the pinned-rank expression stays textually
	// matched to the pinOrderSchemaV60 index expressions.
	queries := []struct {
		name      string
		opts      ListOptions
		wantIndex string
	}{
		{
			name:      "activity",
			opts:      ListOptions{SortByActivity: true},
			wantIndex: "idx_sessions_sidebar_pin_activity",
		},
		{
			name:      "last user activity",
			opts:      ListOptions{},
			wantIndex: "idx_sessions_sidebar_pin_last_user_activity",
		},
	}
	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			query := `SELECT s.id FROM sessions s WHERE s.parent_id IS NULL AND s.archived = FALSE` + store.listOrderBy(tc.opts) + ` LIMIT 100`
			plan := explainQueryPlan(t, store.db, query)
			if !strings.Contains(plan, tc.wantIndex) {
				t.Fatalf("plan does not use %s:\n%s", tc.wantIndex, plan)
			}
			// Only the final session-number tie-break may be sorted separately.
			if strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
				t.Fatalf("plan sorts the whole listing:\n%s", plan)
			}
		})
	}
}

func explainQueryPlan(t *testing.T, db *sql.DB, query string) string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN " + query)
	must.NoErr(t, err, "EXPLAIN QUERY PLAN")
	defer rows.Close()

	var parts []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		must.NoErr(t, rows.Scan(&id, &parent, &notUsed, &detail), "scan plan")
		parts = append(parts, detail)
	}
	must.NoErr(t, rows.Err(), "iterate plan")
	return strings.Join(parts, "\n")
}

func TestSQLiteStoreMigratesLegacyMessagesToResponseSegmentIdentity(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy-stream-identity.db")
	store, err := NewSQLiteStore(Config{Enabled: true, Path: path})
	must.NoErr(t, err, "create current store")
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "create session")
	must.NoErr(t, store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.AssistantText("legacy row"), -1)), "seed legacy row")
	must.NoErr(t, store.Close(), "close current store")

	db, err := sql.Open("sqlite", path)
	must.NoErr(t, err, "open fixture")
	for _, column := range []string{"segment_end_sequence", "segment_start_sequence", "assistant_segment_ordinal", "response_id"} {
		if _, err := db.Exec("ALTER TABLE messages DROP COLUMN " + column); err != nil {
			db.Close()
			t.Fatalf("drop %s: %v", column, err)
		}
	}
	if _, err := db.Exec("UPDATE schema_version SET version = 41"); err != nil {
		db.Close()
		t.Fatalf("rewind schema version: %v", err)
	}
	must.NoErr(t, db.Close(), "close fixture")

	migrated := openTestStore(t, path)
	messages, err := migrated.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err, "read migrated legacy row")
	if len(messages) != 1 || messages[0].ResponseID != "" || messages[0].AssistantSegmentOrdinal != -1 {
		t.Fatalf("migrated legacy row = %+v", messages)
	}
	identified := core.AssistantText("identified row")
	identified.ResponseID = "resp_migrated"
	identified.AssistantSegmentOrdinal = 1
	identified.SegmentStartSequence = 7
	identified.SegmentEndSequence = 9
	must.NoErr(t, migrated.AddMessage(ctx, sess.ID, NewMessage(sess.ID, identified, -1)), "write identified row after migration")
	messages, err = migrated.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err, "read identified row")
	got := messages[len(messages)-1]
	if got.ResponseID != identified.ResponseID || got.AssistantSegmentOrdinal != 1 || got.SegmentStartSequence != 7 || got.SegmentEndSequence != 9 {
		t.Fatalf("identified row after migration = %+v", got)
	}
}

func TestSQLiteAudioMediaRoundTripAndTranscriptVisibility(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audio.db")
	store, err := NewSQLiteStore(Config{Enabled: true, Path: path})
	must.NoErr(t, err)
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "mock", Model: "mock", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess))
	audio := core.MediaArtifact{Reference: "0123456789abcdef0123456789abcdef", SourcePath: "/tmp/speech.mp3", StoredPath: "/store/speech.mp3", MediaType: "audio/mpeg", Name: "speech.mp3", Caption: "Listen"}
	message := NewMessage(sess.ID, core.ToolResultMessageFromOutput("audio-call", "show_media", core.ToolOutput{Media: []core.MediaArtifact{audio}}, nil), 0)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, message))
	must.NoErr(t, store.Close())
	store, err = NewSQLiteStore(Config{Enabled: true, Path: path})
	must.NoErr(t, err)
	defer store.Close()
	messages, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil || len(messages) != 1 {
		t.Fatalf("messages=%v,%v", messages, err)
	}
	result := messages[0].Parts[0].ToolResult
	if len(result.Media) != 1 || result.Media[0] != audio {
		t.Fatalf("media=%+v", result.Media)
	}
	_, index, err := store.GetTranscriptIndex(ctx, sess.ID)
	if err != nil || len(index) != 1 {
		t.Fatalf("audio-only row hidden: index=%v,%v", index, err)
	}
}
