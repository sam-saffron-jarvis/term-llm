package sessiondelete

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/providers/agyacp"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type fakeStore struct {
	deleted string
	err     error
}

func (s *fakeStore) Delete(_ context.Context, id string) error { s.deleted = id; return s.err }
func TestDeleteWarnsOnNativeFailureAndStillDeletesHistory(t *testing.T) {
	old := cleanupNative
	defer func() { cleanupNative = old }()
	cleanupNative = func(context.Context, string) error { return errors.New("agy missing or conversation already gone") }
	store := &fakeStore{}
	if err := Delete(context.Background(), store, "session"); err != nil || store.deleted != "session" {
		t.Fatalf("%s %v", store.deleted, err)
	}
	store.err = errors.New("history failure")
	if err := Delete(context.Background(), store, "session"); !errors.Is(err, store.err) {
		t.Fatal("history error swallowed")
	}
}

func TestAgyHistoryCleanupIncludesRegisteredRootsOnly(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("bound worker platforms")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const token = "sk-tlp-fixture-session-delete"
	const root = "https://cleanup.example.test/agy"
	const unusedRoot = "https://unused.example.test/agy"
	must.NoErr(t, proxyclient.Register([]proxyclient.Binding{
		{Root: root, Kind: proxyclient.AgyNativeKind, Token: token},
		{Root: unusedRoot, Kind: proxyclient.AgyNativeKind, Token: token},
	}))
	personal, err := agyacp.Root()
	must.NoErr(t, err)
	profile := func(root string) string {
		t.Helper()
		dir, err := proxyclient.AgyNativeStateDir(root, token)
		must.NoErr(t, err)
		return filepath.Join(dir, "acp")
	}
	manifest := func(root, owner string) string {
		t.Helper()
		dir := filepath.Join(root, "sessions", owner)
		must.NoErr(t, os.MkdirAll(dir, 0700))
		// Empty native IDs model interrupted setup; no CLI or network is needed.
		must.NoErr(t, os.WriteFile(filepath.Join(dir, "term-llm-state.json"), []byte(`{"owner":"`+owner+`"}`), 0600))
		return dir
	}
	bound := profile(root)
	remove := []string{manifest(personal, "session"), manifest(bound, "session")}
	keep := []string{manifest(bound, "other"), manifest(profile(root+"/unregistered"), "session")}
	must.NoErr(t, cleanAgySessions(t.Context(), "session"))
	for _, dir := range remove {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("owned manifest not removed: %s", dir)
		}
	}
	for _, dir := range keep {
		must.NoErr(t, must.ErrOf(os.Stat(dir)), "removed unrelated manifest")
	}
	if unusedDir := filepath.Dir(profile(unusedRoot)); func() bool { _, err := os.Stat(unusedDir); return !os.IsNotExist(err) }() {
		t.Fatalf("cleanAgySessions eagerly created unused bound directory: %s", unusedDir)
	}
}

func TestAgyHistoryCleanupRefusesSymlinkedSessionsDir(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("bound worker platforms")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const token = "sk-tlp-fixture-symlink-delete"
	const root = "https://symlink.example.test/agy"
	must.NoErr(t, proxyclient.Register([]proxyclient.Binding{{Root: root, Kind: proxyclient.AgyNativeKind, Token: token}}))
	stateDir, err := proxyclient.AgyNativeStateDir(root, token)
	must.NoErr(t, err)
	boundStore := filepath.Join(stateDir, "acp")
	must.NoErr(t, os.MkdirAll(boundStore, 0o700))
	victimStore := t.TempDir()
	victimSession := filepath.Join(victimStore, "sessions", "session")
	must.NoErr(t, os.MkdirAll(victimSession, 0o700))
	must.NoErr(t, os.WriteFile(filepath.Join(victimSession, "term-llm-state.json"), []byte(`{"owner":"session"}`), 0o600))
	must.NoErr(t, os.Symlink(filepath.Join(victimStore, "sessions"), filepath.Join(boundStore, "sessions")))
	if err := cleanAgySessions(t.Context(), "session"); err == nil {
		t.Fatal("symlinked sessions directory was accepted")
	}
	must.NoErr(t, must.ErrOf(os.Stat(victimSession)), "cleanup deleted through symlink into unrelated store")
}
