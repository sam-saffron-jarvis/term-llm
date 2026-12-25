package contain

import (
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestPathsUseXDGConfigHome(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)

	root, err := ContainersRoot()
	must.NoErr(t, err)
	wantRoot := filepath.Join(xdg, "term-llm", "containers")
	if root != wantRoot {
		t.Fatalf("ContainersRoot() = %q, want %q", root, wantRoot)
	}

	dir, err := ContainerDir("foo")
	must.NoErr(t, err)
	if dir != filepath.Join(wantRoot, "foo") {
		t.Fatalf("ContainerDir() = %q", dir)
	}

	compose, err := ComposePath("foo")
	must.NoErr(t, err)
	if compose != filepath.Join(wantRoot, "foo", "compose.yaml") {
		t.Fatalf("ComposePath() = %q", compose)
	}
}
