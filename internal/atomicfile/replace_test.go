package atomicfile

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestReplaceWritesNewContent(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.yaml")
	must.NoErr(t, os.WriteFile(target, []byte("old"), 0o600))
	temp := filepath.Join(dir, ".config.yaml.tmp")
	must.NoErr(t, os.WriteFile(temp, []byte("new"), 0o600))
	must.NoErr(t, Replace(temp, target), "Replace")
	data, err := os.ReadFile(target)
	must.NoErr(t, err)
	if string(data) != "new" {
		t.Fatalf("content = %q", data)
	}
	if _, err := os.Stat(temp); !os.IsNotExist(err) {
		t.Fatalf("temp file still exists: %v", err)
	}
}

func TestReplaceCreatesMissingTarget(t *testing.T) {
	dir := t.TempDir()
	temp := filepath.Join(dir, "temp")
	must.NoErr(t, os.WriteFile(temp, []byte("data"), 0o600))
	target := filepath.Join(dir, "new-file")
	must.NoErr(t, Replace(temp, target), "Replace")
	if data, err := os.ReadFile(target); err != nil || string(data) != "data" {
		t.Fatalf("read = %q, %v", data, err)
	}
}

func TestReplaceReportsMissingTemp(t *testing.T) {
	dir := t.TempDir()
	if err := Replace(filepath.Join(dir, "missing"), filepath.Join(dir, "target")); err == nil {
		t.Fatal("expected error for missing temp file")
	}
}
