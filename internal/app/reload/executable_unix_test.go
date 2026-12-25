//go:build !windows

package reload

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestExecutableCapturedBeforeSymlinkReplacement(t *testing.T) {
	const probe = "TERM_LLM_TEST_RELOAD_EXECUTABLE"
	if os.Getenv(probe) != "" {
		invoked := os.Args[0]
		if Executable() != invoked {
			t.Fatalf("did not preserve invocation symlink: %q != %q", Executable(), invoked)
		}
		must.NoErr(t, os.Remove(invoked))
		must.NoErr(t, os.Symlink(filepath.Join(filepath.Dir(invoked), "new-version"), invoked))
		if Executable() != invoked {
			t.Fatalf("recomputed executable after replacement: %q", Executable())
		}
		return
	}
	current, err := os.Executable()
	must.NoErr(t, err)
	link := filepath.Join(t.TempDir(), "installed")
	must.NoErr(t, os.Symlink(current, link))
	child := exec.Command(link, "-test.run=^TestExecutableCapturedBeforeSymlinkReplacement$")
	child.Env = append(os.Environ(), probe+"=1")
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("symlink capture: %v\n%s", err, output)
	}
}
