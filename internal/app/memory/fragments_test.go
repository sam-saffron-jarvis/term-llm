package memory

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	memorydb "github.com/term-llm/term-llm/internal/memory"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

var (
	testFragmentsEnv           Env
	testFragmentsAddContent    string
	testFragmentsUpdateContent string
)

func setupMemoryFragmentsTest(t *testing.T) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "memory.db")
	t.Setenv("TERM_LLM_MEMORY_DB", "")
	testFragmentsEnv = Env{Agent: "jarvis", DBPath: dbPath}
	testFragmentsAddContent = ""
	testFragmentsUpdateContent = ""
	return dbPath
}

func runFragmentsAdd(args []string) error {
	return FragmentsAdd(FragmentsAddOptions{Env: testFragmentsEnv, Content: testFragmentsAddContent, Source: "manual"}, args)
}

func runFragmentsUpdate(args []string) error {
	return FragmentsUpdate(FragmentsUpdateOptions{Env: testFragmentsEnv, Content: testFragmentsUpdateContent}, args)
}

func runFragmentsDelete(args []string) error {
	return FragmentsDelete(FragmentsDeleteOptions{Env: testFragmentsEnv}, args)
}

func openTestMemoryStore(t *testing.T, dbPath string) *memorydb.Store {
	t.Helper()
	store, err := memorydb.NewStore(memorydb.Config{Path: dbPath})
	must.NoErr(t, err, "NewStore() error")
	return store
}

func setStdin(t *testing.T, content string) {
	t.Helper()
	old := os.Stdin
	r, w, err := os.Pipe()
	must.NoErr(t, err, "os.Pipe() error")
	if _, err := w.WriteString(content); err != nil {
		_ = w.Close()
		_ = r.Close()
		t.Fatalf("write stdin: %v", err)
	}
	if err := w.Close(); err != nil {
		_ = r.Close()
		t.Fatalf("close stdin writer: %v", err)
	}
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = old
		_ = r.Close()
	})
}

func firstFragmentRowID(t *testing.T, dbPath string) int64 {
	t.Helper()
	store := openTestMemoryStore(t, dbPath)
	defer store.Close()

	frags, err := store.ListFragments(context.Background(), memorydb.ListOptions{Agent: "jarvis"})
	must.NoErr(t, err, "ListFragments() error")
	if len(frags) == 0 {
		t.Fatal("expected fragment list, got none")
	}
	return frags[0].RowID
}

func TestMemoryFragmentsAddCreatesFragment(t *testing.T) {
	dbPath := setupMemoryFragmentsTest(t)
	testFragmentsAddContent = "hello world"

	must.NoErr(t, runFragmentsAdd([]string{"fragments/notes/foo.md"}), "runMemoryFragmentsAdd() error")

	store := openTestMemoryStore(t, dbPath)
	defer store.Close()

	frag, err := store.GetFragment(context.Background(), "jarvis", "fragments/notes/foo.md")
	must.NoErr(t, err, "GetFragment() error")
	if frag == nil {
		t.Fatal("expected fragment, got nil")
	}
	if frag.Content != "hello world" {
		t.Fatalf("fragment content = %q, want %q", frag.Content, "hello world")
	}
}

func TestMemoryFragmentsAddConflict(t *testing.T) {
	dbPath := setupMemoryFragmentsTest(t)
	testFragmentsAddContent = "first"

	must.NoErr(t, runFragmentsAdd([]string{"fragments/notes/foo.md"}), "runMemoryFragmentsAdd() error")

	testFragmentsAddContent = "second"
	err := runFragmentsAdd([]string{"fragments/notes/foo.md"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if err.Error() != "fragment already exists: fragments/notes/foo.md — use 'update' instead" {
		t.Fatalf("error = %q", err.Error())
	}

	store := openTestMemoryStore(t, dbPath)
	defer store.Close()

	frag, err := store.GetFragment(context.Background(), "jarvis", "fragments/notes/foo.md")
	must.NoErr(t, err, "GetFragment() error")
	if frag == nil {
		t.Fatal("expected fragment, got nil")
	}
	if frag.Content != "first" {
		t.Fatalf("fragment content = %q, want %q", frag.Content, "first")
	}
}

func TestMemoryFragmentsUpdateModifiesContent(t *testing.T) {
	dbPath := setupMemoryFragmentsTest(t)
	testFragmentsAddContent = "original"

	must.NoErr(t, runFragmentsAdd([]string{"fragments/notes/foo.md"}), "runMemoryFragmentsAdd() error")

	testFragmentsUpdateContent = "updated"
	must.NoErr(t, runFragmentsUpdate([]string{"fragments/notes/foo.md"}), "runMemoryFragmentsUpdate() error")

	store := openTestMemoryStore(t, dbPath)
	defer store.Close()

	frag, err := store.GetFragment(context.Background(), "jarvis", "fragments/notes/foo.md")
	must.NoErr(t, err, "GetFragment() error")
	if frag == nil {
		t.Fatal("expected fragment, got nil")
	}
	if frag.Content != "updated" {
		t.Fatalf("fragment content = %q, want %q", frag.Content, "updated")
	}
}

func TestMemoryFragmentsUpdateMissing(t *testing.T) {
	setupMemoryFragmentsTest(t)
	testFragmentsUpdateContent = "updated"

	err := runFragmentsUpdate([]string{"fragments/notes/missing.md"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if err.Error() != "fragment not found: fragments/notes/missing.md — use 'add' to create it" {
		t.Fatalf("error = %q", err.Error())
	}
}

func TestUpdateFragmentByNumericID(t *testing.T) {
	dbPath := setupMemoryFragmentsTest(t)
	testFragmentsAddContent = "original"

	must.NoErr(t, runFragmentsAdd([]string{"fragments/notes/foo.md"}), "runMemoryFragmentsAdd() error")

	rowID := firstFragmentRowID(t, dbPath)

	testFragmentsUpdateContent = "updated"
	must.NoErr(t, runFragmentsUpdate([]string{fmt.Sprintf("%d", rowID)}), "runMemoryFragmentsUpdate() error")

	store := openTestMemoryStore(t, dbPath)
	defer store.Close()

	frag, err := store.GetFragment(context.Background(), "jarvis", "fragments/notes/foo.md")
	must.NoErr(t, err, "GetFragment() error")
	if frag == nil {
		t.Fatal("expected fragment, got nil")
	}
	if frag.Content != "updated" {
		t.Fatalf("fragment content = %q, want %q", frag.Content, "updated")
	}
}

func TestUpdateFragmentNotFound(t *testing.T) {
	setupMemoryFragmentsTest(t)
	testFragmentsUpdateContent = "updated"

	err := runFragmentsUpdate([]string{"9999"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if err.Error() != "fragment not found or content unchanged: rowid 9999" {
		t.Fatalf("error = %q", err.Error())
	}
}

func TestDeleteFragmentByNumericID(t *testing.T) {
	dbPath := setupMemoryFragmentsTest(t)
	testFragmentsAddContent = "original"

	must.NoErr(t, runFragmentsAdd([]string{"fragments/notes/foo.md"}), "runMemoryFragmentsAdd() error")

	rowID := firstFragmentRowID(t, dbPath)

	must.NoErr(t, runFragmentsDelete([]string{fmt.Sprintf("%d", rowID)}), "runMemoryFragmentsDelete() error")

	store := openTestMemoryStore(t, dbPath)
	defer store.Close()

	frag, err := store.GetFragment(context.Background(), "jarvis", "fragments/notes/foo.md")
	must.NoErr(t, err, "GetFragment() error")
	if frag != nil {
		t.Fatalf("expected fragment to be deleted")
	}
}

func TestDeleteFragmentNotFound(t *testing.T) {
	setupMemoryFragmentsTest(t)

	err := runFragmentsDelete([]string{"9999"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if err.Error() != "fragment not found: rowid 9999" {
		t.Fatalf("error = %q", err.Error())
	}
}

func TestMemoryFragmentsDeleteRemovesFragment(t *testing.T) {
	dbPath := setupMemoryFragmentsTest(t)
	testFragmentsAddContent = "original"

	must.NoErr(t, runFragmentsAdd([]string{"fragments/notes/foo.md"}), "runMemoryFragmentsAdd() error")

	must.NoErr(t, runFragmentsDelete([]string{"fragments/notes/foo.md"}), "runMemoryFragmentsDelete() error")

	store := openTestMemoryStore(t, dbPath)
	defer store.Close()

	frag, err := store.GetFragment(context.Background(), "jarvis", "fragments/notes/foo.md")
	must.NoErr(t, err, "GetFragment() error")
	if frag != nil {
		t.Fatalf("expected fragment to be deleted")
	}
}

func TestMemoryFragmentsDeleteMissing(t *testing.T) {
	setupMemoryFragmentsTest(t)

	err := runFragmentsDelete([]string{"fragments/notes/missing.md"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if err.Error() != "fragment not found: fragments/notes/missing.md" {
		t.Fatalf("error = %q", err.Error())
	}
}

func TestMemoryFragmentsAddReadsStdin(t *testing.T) {
	dbPath := setupMemoryFragmentsTest(t)
	testFragmentsAddContent = ""
	setStdin(t, "stdin add")

	must.NoErr(t, runFragmentsAdd([]string{"fragments/notes/stdin.md"}), "runMemoryFragmentsAdd() error")

	store := openTestMemoryStore(t, dbPath)
	defer store.Close()

	frag, err := store.GetFragment(context.Background(), "jarvis", "fragments/notes/stdin.md")
	must.NoErr(t, err, "GetFragment() error")
	if frag == nil {
		t.Fatal("expected fragment, got nil")
	}
	if frag.Content != "stdin add" {
		t.Fatalf("fragment content = %q, want %q", frag.Content, "stdin add")
	}
}

func TestMemoryFragmentsUpdateReadsStdin(t *testing.T) {
	dbPath := setupMemoryFragmentsTest(t)
	testFragmentsAddContent = "original"

	must.NoErr(t, runFragmentsAdd([]string{"fragments/notes/stdin-update.md"}), "runMemoryFragmentsAdd() error")

	testFragmentsUpdateContent = ""
	setStdin(t, "stdin update")
	must.NoErr(t, runFragmentsUpdate([]string{"fragments/notes/stdin-update.md"}), "runMemoryFragmentsUpdate() error")

	store := openTestMemoryStore(t, dbPath)
	defer store.Close()

	frag, err := store.GetFragment(context.Background(), "jarvis", "fragments/notes/stdin-update.md")
	must.NoErr(t, err, "GetFragment() error")
	if frag == nil {
		t.Fatal("expected fragment, got nil")
	}
	if frag.Content != "stdin update" {
		t.Fatalf("fragment content = %q, want %q", frag.Content, "stdin update")
	}
}
