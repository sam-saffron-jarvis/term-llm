//go:build unix

package session

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

// Only the child changes umask: other tests may run concurrently in the parent.
func TestSQLitePrivatePermissions(t *testing.T) {
	if os.Getenv("TERM_LLM_SESSION_PERMISSIONS_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestSQLitePrivatePermissions$", "-test.v")
		cmd.Env = append(os.Environ(), "TERM_LLM_SESSION_PERMISSIONS_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("permissions subprocess: %v\n%s", err, out)
		}
		return
	}
	syscall.Umask(0)

	t.Run("new default storage", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("XDG_DATA_HOME", root)
		path, err := GetDBPath()
		must.NoErr(t, err)
		store, err := NewSQLiteStore(Config{Enabled: true})
		must.NoErr(t, err)
		defer store.Close()
		assertStorageMode(t, filepath.Dir(path), 0o700)
		assertDatabaseModes(t, path)
	})

	t.Run("repair existing storage only", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("XDG_DATA_HOME", root)
		path, err := GetDBPath()
		must.NoErr(t, err)
		store, err := NewSQLiteStore(Config{Enabled: true})
		must.NoErr(t, err)
		defer store.Close()
		// Keep the first connection open so WAL/SHM survive until the next open.
		for _, name := range []string{path, path + "-wal", path + "-shm"} {
			must.NoErr(t, os.Chmod(name, 0o644))
		}
		must.NoErr(t, os.Chmod(filepath.Dir(path), 0o755))
		must.NoErr(t, os.Chmod(root, 0o755))
		unrelated := filepath.Join(filepath.Dir(path), "unrelated.yaml")
		must.NoErr(t, os.WriteFile(unrelated, []byte("unrelated\n"), 0o644))
		reopened, err := NewSQLiteStore(Config{Enabled: true})
		must.NoErr(t, err)
		defer reopened.Close()
		assertDatabaseModes(t, path)
		assertStorageMode(t, filepath.Dir(path), 0o700)
		assertStorageMode(t, root, 0o755)
		assertStorageMode(t, unrelated, 0o644)
	})

	t.Run("custom existing parent stays unchanged", func(t *testing.T) {
		dir := t.TempDir()
		must.NoErr(t, os.Chmod(dir, 0o755))
		path := filepath.Join(dir, "custom.db")
		store, err := NewSQLiteStore(Config{Path: path})
		must.NoErr(t, err)
		defer store.Close()
		assertDatabaseModes(t, path)
		assertStorageMode(t, dir, 0o755)
		// SQLite removes WAL/SHM on the last close. Reopening must recreate
		// them privately without a per-connection or per-write chmod hook.
		must.NoErr(t, store.Close())
		reopened, err := NewSQLiteStore(Config{Path: path})
		must.NoErr(t, err)
		defer reopened.Close()
		must.NoErr(t, must.ErrOf(reopened.db.Exec("INSERT INTO metadata (key, value) VALUES ('permission-test', 'private')")))
		assertDatabaseModes(t, path)
	})

	t.Run("new custom parent is private", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "new", "custom.db")
		store, err := NewSQLiteStore(Config{Path: path})
		must.NoErr(t, err)
		defer store.Close()
		assertStorageMode(t, filepath.Dir(path), 0o700)
		assertDatabaseModes(t, path)
	})

	t.Run("reject symlinks without changing their targets", func(t *testing.T) {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			t.Run("database"+suffix, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "sessions.db")
				target := filepath.Join(dir, "unrelated.yaml")
				must.NoErr(t, os.WriteFile(target, []byte("unrelated\n"), 0o644))
				must.NoErr(t, os.Symlink(target, path+suffix))
				store, err := NewSQLiteStore(Config{Path: path})
				if err == nil {
					store.Close()
					t.Fatal("expected a non-regular session file to be rejected")
				}
				assertStorageMode(t, target, 0o644)
				data, err := os.ReadFile(target)
				if err != nil || string(data) != "unrelated\n" {
					t.Fatalf("symlink target changed: %q, %v", data, err)
				}
			})
		}
	})

	t.Run("read only leaves permissions unchanged", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "readonly.db")
		store, err := NewSQLiteStore(Config{Path: path})
		must.NoErr(t, err)
		must.NoErr(t, store.Close())
		must.NoErr(t, os.Chmod(path, 0o644))
		reader, err := NewSQLiteStore(Config{Path: path, ReadOnly: true})
		must.NoErr(t, err)
		defer reader.Close()
		assertStorageMode(t, path, 0o644)
	})
}

func assertDatabaseModes(t *testing.T, path string) {
	t.Helper()
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		assertStorageMode(t, name, 0o600)
	}
}

func assertStorageMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	must.NoErr(t, err)
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s mode = %04o, want %04o", path, got, want)
	}
}

func TestSQLitePrivatePermissionsMemory(t *testing.T) {
	store := openTestStore(t, ":memory:")
	must.NoErr(t, store.db.PingContext(context.Background()))
}
