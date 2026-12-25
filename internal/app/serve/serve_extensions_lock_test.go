package serve

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestDisabledExtensionsIgnoreABrokenDirectory(t *testing.T) {
	e := extensionFixture(t)
	dir := filepath.Dir(e.manager.Status().ConfigPath)
	must.NoErr(t, os.WriteFile(filepath.Join(dir, ".transaction.json"), []byte("{"), 0644))
	if err := e.reload(); err == nil || !strings.Contains(err.Error(), "not a valid change record") {
		t.Fatalf("rescan of a broken directory: err = %v", err)
	}
	e.disabled = true
	must.NoErr(t, e.reload(), "--disable-extensions still read the directory")
}
