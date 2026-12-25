package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/cmd"
	"github.com/term-llm/term-llm/internal/docsgen"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestReferenceDocsUpToDate(t *testing.T) {
	dir := filepath.Join("..", "..", "docs-site", "content", "reference")
	must.NoErr(t, docsgen.Sync(dir, docsgen.Pages(cmd.ReferenceCommand()), true))
}

func TestSyncReportsDriftWithoutWriting(t *testing.T) {
	page := docsgen.Page{Path: "page.md", Section: "example", Content: "current"}
	dir := t.TempDir()
	path := filepath.Join(dir, page.Path)
	stale := "before\n<!-- BEGIN GENERATED: example -->\nstale\n<!-- END GENERATED: example -->\nafter\n"
	must.NoErr(t, os.WriteFile(path, []byte(stale), 0600))
	if err := docsgen.Sync(dir, []docsgen.Page{page}, true); err == nil || !strings.Contains(err.Error(), "run make docs") {
		t.Fatalf("expected actionable drift error, got %v", err)
	}
	contents, err := os.ReadFile(path)
	if err != nil || string(contents) != stale {
		t.Fatalf("check modified source: %q, %v", contents, err)
	}
	must.NoErr(t, docsgen.Sync(dir, []docsgen.Page{page}, false))
	must.NoErr(t, docsgen.Sync(dir, []docsgen.Page{page}, true), "regenerated docs still drift")
}

func TestRenderRequiresOrderedMarkers(t *testing.T) {
	page := docsgen.Page{Path: "test.md", Section: "example", Content: "new\n"}
	for _, input := range []string{"missing", "<!-- END GENERATED: example -->\n<!-- BEGIN GENERATED: example -->"} {
		if _, err := docsgen.Render([]byte(input), page); err == nil {
			t.Fatalf("expected marker error for %q", input)
		}
	}
	original := "prose\n<!-- BEGIN GENERATED: example -->\nold\n<!-- END GENERATED: example -->\nmore prose\n"
	got, err := docsgen.Render([]byte(original), page)
	if err != nil || !strings.Contains(string(got), "prose\n<!-- BEGIN GENERATED: example -->\nnew\n<!-- END GENERATED: example -->\nmore prose") {
		t.Fatalf("Render = %s, %v", got, err)
	}
}
