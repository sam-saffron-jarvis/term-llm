//go:build !js

package tools

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

// TestResolveToolPath_TildeExpanded verifies that resolveToolPathInBase correctly
// expands a bare ~ to the user's home directory.
func TestResolveToolPath_TildeExpanded(t *testing.T) {
	t.Parallel()

	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("cannot determine home dir")
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		t.Skip("cannot canonicalize home dir")
	}
	got, err := resolveToolPathInBase("~", false, "")
	must.NoErr(t, err, "resolveToolPathInBase(~) returned error")
	if got != home {
		t.Errorf("resolveToolPathInBase(~) = %q, want canonical home %q", got, home)
	}
}

// TestResolveToolPath_TildeSlashExpanded verifies ~/subpath expansion.
func TestResolveToolPath_TildeSlashExpanded(t *testing.T) {
	t.Parallel()

	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("cannot determine home dir")
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		t.Skip("cannot canonicalize home dir")
	}
	// Use a subpath that is guaranteed to exist so canonicalizePath doesn't fail.
	got, err := resolveToolPathInBase("~/", false, "")
	must.NoErr(t, err, "resolveToolPathInBase(~/) returned error")
	if got != home {
		t.Errorf("resolveToolPathInBase(~/) = %q, want canonical home %q", got, home)
	}
}
