//go:build !windows

package credentials

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/fileprivacy"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestWriteFileAtomicFailureLeavesExistingFileUntouched(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permission failure is not reliable as root")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "creds.json")
	original := []byte(`{"access_token":"old"}`)
	must.NoErr(t, os.WriteFile(path, original, 0o600), "write original")
	must.NoErr(t, os.Chmod(dir, 0o500), "chmod read-only")
	defer func() { _ = os.Chmod(dir, 0o700) }()

	if err := fileprivacy.WriteFileAtomic(path, []byte(`{"access_token":"new"}`)); err == nil {
		t.Fatal("writeFileAtomic succeeded unexpectedly")
	}
	got, err := os.ReadFile(path)
	must.NoErr(t, err, "read original after failed write")
	if string(got) != string(original) {
		t.Fatalf("file contents changed after failed write: %q", got)
	}
}
