// Package sessiontest opens real SQLite session stores for tests and closes them on cleanup.
package sessiontest

import (
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/session"
)

// New opens a store in a new temporary directory and closes it when the test ends.
func New(t testing.TB) *session.SQLiteStore {
	t.Helper()
	return Open(t, filepath.Join(t.TempDir(), "sessions.db"))
}

// Open opens the store at path and closes it when the test ends.
func Open(t testing.TB, path string) *session.SQLiteStore {
	t.Helper()
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: path})
	if err != nil {
		t.Fatalf("open session store %q: %v", path, err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}
