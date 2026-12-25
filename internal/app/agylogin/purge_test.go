package agylogin

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestPurgeLegacyCopiesDoesNotReadOrFollowLogin(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	profile := filepath.Join(cache, "term-llm", "agy-bin", "profile")
	token := filepath.Join(profile, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	keys := filepath.Join(profile, "Library", "Keychains")
	must.NoErr(t, os.MkdirAll(filepath.Dir(token), 0700))
	must.NoErr(t, os.MkdirAll(keys, 0700))
	must.NoErr(t, os.WriteFile(token, []byte("synthetic unread token"), 0000))
	original := filepath.Join(t.TempDir(), "original")
	must.NoErr(t, os.WriteFile(original, []byte("keep"), 0600))
	if err := os.Symlink(original, filepath.Join(keys, "login.keychain-db")); err != nil {
		t.Skip(err)
	}
	regular := filepath.Join(keys, "login.keychain")
	must.NoErr(t, os.WriteFile(regular, []byte("not a link"), 0600))
	must.NoErr(t, PurgeLegacyCopies())
	if _, err := os.Lstat(token); !os.IsNotExist(err) {
		t.Fatalf("token copy remains: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(keys, "login.keychain-db")); !os.IsNotExist(err) {
		t.Fatal("link remains")
	}
	if data, err := os.ReadFile(original); err != nil || string(data) != "keep" {
		t.Fatal("original changed")
	}
	must.NoErr(t, must.ErrOf(os.Stat(regular)), "regular keychain file changed")
}
