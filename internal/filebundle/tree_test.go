package filebundle

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func openTestBundle(t *testing.T) (*os.Root, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "b", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"b/M": "manifest", "b/sub/x": "x"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	collection, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { collection.Close() })
	return collection, dir
}

func treeRevision(t *testing.T, collection *os.Root) string {
	t.Helper()
	b, err := Open(collection, "b")
	if err != nil {
		t.Fatal(err)
	}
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
	if err := os.WriteFile(filepath.Join(dir, "b/sub/x"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	second := treeRevision(t, collection)
	if second == first {
		t.Fatal("content change kept the revision")
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(filepath.Join(dir, "b/sub/x"), 0o755); err != nil {
			t.Fatal(err)
		}
		if treeRevision(t, collection) == second {
			t.Fatal("mode change kept the revision")
		}
	}
}

func TestRenameAndRemoveDir(t *testing.T) {
	collection, dir := openTestBundle(t)
	if err := os.Mkdir(filepath.Join(dir, "taken"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := RenameDir(collection, "b", "taken"); !errors.Is(err, ErrConflict) {
		t.Fatalf("rename onto an existing directory = %v", err)
	}
	if err := RenameDir(collection, "b", "c"); err != nil {
		t.Fatal(err)
	}
	if err := RemoveDir(collection, "c", "M"); err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := b.ReadLimit("M", 4); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized read = %v", err)
	}
	if file, err := b.ReadLimit("M", 8); err != nil || string(file.Data) != "manifest" {
		t.Fatalf("read at the limit = %+v, %v", file, err)
	}
	// Without the policy, edits and reads keep their unbounded behavior.
	huge := map[string]*Edit{"M": {Data: make([]byte, MaxFileBytes+1)}}
	if err := ValidateEdits(huge, "M", true); err != nil {
		t.Fatalf("default write = %v", err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	// b holds M, sub and sub/x; existing paths and deletions add nothing.
	if err := CheckLimits(b, map[string]*Edit{"M": {}, "sub/x": nil, "sub/y": {}}); err != nil {
		t.Fatal(err)
	}
	full := map[string]*Edit{"M": {}}
	for i := range MaxTreeEntries - 1 {
		full[fmt.Sprintf("d/%d", i)] = &Edit{} // plus the new directory d
	}
	if err := CheckLimits(nil, full); !errors.Is(err, ErrInvalid) {
		t.Fatalf("create beyond the tree limit = %v", err)
	}
	if err := ValidateEdits(full, "M", true); err != nil {
		t.Fatalf("capacity isn't default policy: %v", err)
	}
	delete(full, "d/0")
	if err := CheckLimits(nil, full); err != nil {
		t.Fatalf("create at the tree limit = %v", err)
	}
	if err := CheckLimits(b, full); !errors.Is(err, ErrInvalid) {
		t.Fatalf("update beyond the tree limit = %v", err)
	}
}
