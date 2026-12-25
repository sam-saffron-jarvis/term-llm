package filebundle

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func openTestBundle(t *testing.T) (*os.Root, string) {
	t.Helper()
	dir := t.TempDir()
	must.NoErr(t, os.MkdirAll(filepath.Join(dir, "b", "sub"), 0o755))
	for name, data := range map[string]string{"b/M": "manifest", "b/sub/x": "x"} {
		must.NoErr(t, os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644))
	}
	collection, err := os.OpenRoot(dir)
	must.NoErr(t, err)
	t.Cleanup(func() { collection.Close() })
	return collection, dir
}

func treeRevision(t *testing.T, collection *os.Root) string {
	t.Helper()
	b, err := Open(collection, "b")
	must.NoErr(t, err)
	defer b.Close()
	entries, revision, err := b.Tree()
	if err != nil || len(entries) != 3 || entries[2].Path != "sub/x" || entries[2].Revision == "" {
		t.Fatalf("tree = %+v, %v", entries, err)
	}
	return revision
}

func TestTreeRevisionTracksContentAndMode(t *testing.T) {
	collection, dir := openTestBundle(t)
	first := treeRevision(t, collection)
	if again := treeRevision(t, collection); again != first {
		t.Fatal("revision is not stable")
	}
	must.NoErr(t, os.WriteFile(filepath.Join(dir, "b/sub/x"), []byte("y"), 0o644))
	second := treeRevision(t, collection)
	if second == first {
		t.Fatal("content change kept the revision")
	}
	if runtime.GOOS != "windows" {
		must.NoErr(t, os.Chmod(filepath.Join(dir, "b/sub/x"), 0o755))
		if treeRevision(t, collection) == second {
			t.Fatal("mode change kept the revision")
		}
	}
}

func TestRenameAndRemoveDir(t *testing.T) {
	collection, dir := openTestBundle(t)
	must.NoErr(t, os.Mkdir(filepath.Join(dir, "taken"), 0o755))
	if err := RenameDir(collection, "b", "taken"); !errors.Is(err, ErrConflict) {
		t.Fatalf("rename onto an existing directory = %v", err)
	}
	must.NoErr(t, RenameDir(collection, "b", "c"))
	must.NoErr(t, RemoveDir(collection, "c", "M"))
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "taken" {
		t.Fatalf("collection after removal = %v, %v", entries, err)
	}
	if err := RemoveDir(collection, "c", "M"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("second removal = %v", err)
	}
}

func TestDecodeEdits(t *testing.T) {
	data, bad := "AP8=", "!"
	edits, err := DecodeEdits(map[string]*WireFile{"a": {Data: &data, Executable: new(true)}, "gone": nil})
	if err != nil || string(edits["a"].Data) != "\x00\xff" || !*edits["a"].Executable || edits["gone"] != nil {
		t.Fatalf("edits = %+v, %v", edits, err)
	}
	for _, input := range []*WireFile{{}, {Data: &bad}} {
		if _, err := DecodeEdits(map[string]*WireFile{"a": input}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("DecodeEdits(%+v) = %v", input, err)
		}
	}
}

func TestLimitsAreOptIn(t *testing.T) {
	collection, _ := openTestBundle(t)
	b, err := Open(collection, "b")
	must.NoErr(t, err)
	defer b.Close()
	if _, err := b.ReadLimit("M", 4); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized read = %v", err)
	}
	if file, err := b.ReadLimit("M", 8); err != nil || string(file.Data) != "manifest" {
		t.Fatalf("read at the limit = %+v, %v", file, err)
	}
	// Without the policy, edits and reads keep their unbounded behavior.
	huge := map[string]*Edit{"M": {Data: make([]byte, MaxFileBytes+1)}}
	must.NoErr(t, ValidateEdits(huge, "M", true), "default write")
	if err := CheckLimits(nil, huge); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized write = %v", err)
	}
	if err := CheckLimits(nil, map[string]*Edit{"/abs": {}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unvalidated path = %v", err)
	}
}

func TestCapacityCountsFilesAndNewDirectories(t *testing.T) {
	collection, _ := openTestBundle(t)
	b, err := Open(collection, "b")
	must.NoErr(t, err)
	defer b.Close()
	// b holds M, sub and sub/x; existing paths and deletions add nothing.
	must.NoErr(t, CheckLimits(b, map[string]*Edit{"M": {}, "sub/x": nil, "sub/y": {}}))
	full := map[string]*Edit{"M": {}}
	for i := range MaxTreeEntries - 1 {
		full[fmt.Sprintf("d/%d", i)] = &Edit{} // plus the new directory d
	}
	if err := CheckLimits(nil, full); !errors.Is(err, ErrInvalid) {
		t.Fatalf("create beyond the tree limit = %v", err)
	}
	must.NoErr(t, ValidateEdits(full, "M", true), "capacity isn't default policy")
	delete(full, "d/0")
	must.NoErr(t, CheckLimits(nil, full), "create at the tree limit")
	if err := CheckLimits(b, full); !errors.Is(err, ErrInvalid) {
		t.Fatalf("update beyond the tree limit = %v", err)
	}
}
