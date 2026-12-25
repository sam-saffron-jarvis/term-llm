package session

import (
	"path/filepath"
	"testing"
)

// newTestStore opens a store in a new temporary directory and closes it when the test ends.
func newTestStore(t testing.TB) *SQLiteStore {
	t.Helper()
	return openTestStore(t, filepath.Join(t.TempDir(), "sessions.db"))
}

// openTestStore opens the store at path and closes it when the test ends.
func openTestStore(t testing.TB, path string) *SQLiteStore {
	t.Helper()
	store, err := NewSQLiteStore(Config{Enabled: true, Path: path})
	if err != nil {
		t.Fatalf("open session store %q: %v", path, err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}
