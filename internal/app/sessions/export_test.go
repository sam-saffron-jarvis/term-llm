package sessions

import (
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/session/export"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestGistPreviewURL(t *testing.T) {
	if got, want := export.GistPreviewURL("abcdef123456"), "https://gisthost.github.io/?abcdef123456/index.html"; got != want {
		t.Fatalf("GistPreviewURL = %q, want %q", got, want)
	}
	for _, invalid := range []string{"", "not/valid", "abc?x=1", "ABC"} {
		if got := export.GistPreviewURL(invalid); got != "" {
			t.Errorf("export.GistPreviewURL(%q) = %q, want empty", invalid, got)
		}
	}
}

func TestBuildSessionGistFiles(t *testing.T) {
	sess := &session.Session{ID: "abcdef", Name: "Export", Provider: "test", Model: "model", CreatedAt: time.Now()}
	messages := []session.Message{{Role: core.RoleUser, TextContent: "hello", Parts: []core.Part{{Type: core.PartText, Text: "hello"}}}}
	files, err := export.GistFiles(sess, messages, export.Options{})
	must.NoErr(t, err)
	if len(files) != 2 {
		t.Fatalf("got %d files, want 2", len(files))
	}
	if !strings.Contains(files["session.md"], "hello") {
		t.Error("session.md missing transcript")
	}
	if !strings.Contains(files["index.html"], "<!doctype html>") || !strings.Contains(files["index.html"], "hello") {
		t.Error("index.html missing self-contained transcript")
	}
}
