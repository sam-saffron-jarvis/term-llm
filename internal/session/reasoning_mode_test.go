package session

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestSQLiteStorePersistsReasoningMode(t *testing.T) {
	store := newTestStore(t)

	ctx := context.Background()
	sess := &Session{
		ID:            NewID(),
		Provider:      "openai",
		ProviderKey:   "openai",
		Model:         "gpt-5.6-sol",
		ReasoningMode: "pro",
		Mode:          ModeChat,
	}
	must.NoErr(t, store.Create(ctx, sess), "Create() error")
	got, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get() error")
	if got == nil || got.ReasoningMode != "pro" {
		t.Fatalf("created session = %+v, want reasoning_mode pro", got)
	}

	got.ReasoningMode = ""
	must.NoErr(t, store.Update(ctx, got), "Update() error")
	got, err = store.Get(ctx, sess.ID)
	must.NoErr(t, err, "Get() after update error")
	if got == nil || got.ReasoningMode != "" {
		t.Fatalf("updated session = %+v, want empty reasoning_mode", got)
	}
}

func TestSQLiteStoreMigratesVersion35ReasoningMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	db, err := sql.Open("sqlite", path)
	must.NoErr(t, err, "sql.Open() error")
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		t.Fatalf("create schema: %v", err)
	}
	if _, err := db.Exec("ALTER TABLE sessions DROP COLUMN reasoning_mode"); err != nil {
		db.Close()
		t.Fatalf("remove reasoning_mode from version 35 fixture: %v", err)
	}
	if _, err := db.Exec("CREATE TABLE schema_version (version INTEGER NOT NULL); INSERT INTO schema_version(version) VALUES (35)"); err != nil {
		db.Close()
		t.Fatalf("set schema version: %v", err)
	}
	must.NoErr(t, db.Close(), "close fixture DB")

	store := openTestStore(t, path)
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "openai", Model: "gpt-5.6-sol", ReasoningMode: "pro", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create() after migration error")
	got, err := store.Get(ctx, sess.ID)
	if err != nil || got == nil || got.ReasoningMode != "pro" {
		t.Fatalf("Get() after migration = %+v, err=%v", got, err)
	}
}
