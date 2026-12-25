package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func newSessionFileTestStore(t *testing.T) (session.Store, string, string) {
	t.Helper()
	store := sessiontest.New(t)

	workspace := t.TempDir()
	now := time.Now()
	sess := &session.Session{
		ID:        "sess-file-1",
		CWD:       workspace,
		CreatedAt: now,
		UpdatedAt: now,
	}
	must.NoErr(t, store.Create(context.Background(), sess), "Create session")
	return store, workspace, sess.ID
}

func requestSessionFile(srv *serveServer, method, sessionID, targetPath string) *httptest.ResponseRecorder {
	u := "/v1/sessions/" + sessionID + "/file"
	if targetPath != "" {
		u += "?path=" + url.QueryEscape(targetPath)
	}
	rr := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(method, u, nil))
	return rr
}

func TestSessionFileReadTextMarkdownDirectoryAndBinary(t *testing.T) {
	store, workspace, sessionID := newSessionFileTestStore(t)
	srv := &serveServer{store: store}

	subDir := filepath.Join(workspace, "docs")
	must.NoErr(t, os.MkdirAll(subDir, 0o755))
	goFile := filepath.Join(workspace, "main.go")
	must.NoErr(t, os.WriteFile(goFile, []byte("package main\n\nfunc main() {}\n"), 0o644))
	mdFile := filepath.Join(subDir, "notes.md")
	must.NoErr(t, os.WriteFile(mdFile, []byte("# Notes\n\nHello\n"), 0o644))
	binFile := filepath.Join(workspace, "image.png")
	must.NoErr(t, os.WriteFile(binFile, []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x01}, 0o644))

	// Text file by absolute path
	rr := requestSessionFile(srv, http.MethodGet, sessionID, goFile)
	webtest.Status(t, rr, http.StatusOK, "go file")
	if got := rr.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("Cache-Control = %q, want private, no-store", got)
	}
	if got := rr.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	var resp sessionFileResponse
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &resp), "decode")
	if resp.Kind != "text" || resp.Language != "go" || resp.Markdown || resp.DisplayPath != "main.go" || resp.LineCount != 3 || !strings.Contains(resp.Content, "func main()") {
		t.Fatalf("unexpected go response: %+v", resp)
	}

	// Markdown file by relative path
	rr = requestSessionFile(srv, http.MethodGet, sessionID, "docs/notes.md")
	webtest.Status(t, rr, http.StatusOK, "md file")
	resp = sessionFileResponse{}
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &resp), "decode")
	if resp.Kind != "text" || !resp.Markdown || resp.DisplayPath != "docs/notes.md" || resp.ParentPath == "" {
		t.Fatalf("unexpected md response: %+v", resp)
	}

	// Binary file
	rr = requestSessionFile(srv, http.MethodGet, sessionID, binFile)
	webtest.Status(t, rr, http.StatusOK, "binary file")
	resp = sessionFileResponse{}
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &resp), "decode")
	if resp.Kind != "binary" || resp.Content != "" || resp.Size != 10 {
		t.Fatalf("unexpected binary response: %+v", resp)
	}

	// Directory listing (dirs first, then files)
	rr = requestSessionFile(srv, http.MethodGet, sessionID, workspace)
	webtest.Status(t, rr, http.StatusOK, "dir")
	resp = sessionFileResponse{}
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &resp), "decode")
	if resp.Kind != "directory" || resp.DisplayPath != "." || resp.ParentPath != "" {
		t.Fatalf("unexpected dir response: %+v", resp)
	}
	if len(resp.Entries) != 3 || !resp.Entries[0].IsDir || resp.Entries[0].Name != "docs" || resp.Entries[1].Name != "image.png" || resp.Entries[2].Name != "main.go" {
		t.Fatalf("unexpected dir entries: %+v", resp.Entries)
	}
}

func TestSessionFileEnforcesWorkspaceBoundaryAndSymlinks(t *testing.T) {
	store, workspace, sessionID := newSessionFileTestStore(t)
	srv := &serveServer{store: store}

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	must.NoErr(t, os.WriteFile(outsideFile, []byte("top-secret"), 0o644))
	symlink := filepath.Join(workspace, "escape.txt")
	must.NoErr(t, os.Symlink(outsideFile, symlink))

	for _, tc := range []struct {
		name   string
		path   string
		status int
		code   string
	}{
		{"outside existing", outsideFile, http.StatusForbidden, "outside_workspace"},
		{"outside missing (no oracle)", filepath.Join(outsideDir, "missing.txt"), http.StatusForbidden, "outside_workspace"},
		{"dotdot traversal", filepath.Join(workspace, "..", filepath.Base(outsideDir), "secret.txt"), http.StatusForbidden, "outside_workspace"},
		{"symlink escape", symlink, http.StatusForbidden, "outside_workspace"},
		{"missing inside workspace", filepath.Join(workspace, "does-not-exist.go"), http.StatusNotFound, "file_not_found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := requestSessionFile(srv, http.MethodGet, sessionID, tc.path)
			webtest.Status(t, rr, tc.status)
			if !strings.Contains(rr.Body.String(), tc.code) {
				t.Fatalf("body = %s, want code %q", rr.Body.String(), tc.code)
			}
		})
	}

	// Directory listing must skip escaping symlinks.
	rr := requestSessionFile(srv, http.MethodGet, sessionID, workspace)
	webtest.Status(t, rr, http.StatusOK, "dir")
	var resp sessionFileResponse
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	for _, entry := range resp.Entries {
		if entry.Name == "escape.txt" {
			t.Fatalf("escaping symlink leaked into directory listing: %+v", entry)
		}
	}
}

func TestSessionFileHonorsWorkspaceGrants(t *testing.T) {
	store, _, sessionID := newSessionFileTestStore(t)
	srv := &serveServer{store: store}

	extraRepo := t.TempDir()
	extraFile := filepath.Join(extraRepo, "README.md")
	must.NoErr(t, os.WriteFile(extraFile, []byte("# Reference\n"), 0o644))

	// Rejected before grant
	webtest.Status(t, requestSessionFile(srv, http.MethodGet, sessionID, extraFile), http.StatusForbidden, "before grant")

	grantStore, ok := session.AsWorkspaceGrantStore(store)
	if !ok {
		t.Fatal("expected SQLiteStore to support WorkspaceGrantStore")
	}
	must.NoErr(t, grantStore.SaveWorkspaceGrant(context.Background(), sessionID, session.WorkspaceGrant{
		ID:         "grant-ref",
		Path:       extraRepo,
		Access:     session.WorkspaceAccessRead,
		Provenance: "user_approved",
		Rationale:  "reference repo",
	}), "SaveWorkspaceGrant")

	rr := requestSessionFile(srv, http.MethodGet, sessionID, extraFile)
	webtest.Status(t, rr, http.StatusOK, "after grant")
	var resp sessionFileResponse
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	if resp.DisplayPath != "README.md" || resp.Content != "# Reference\n" {
		t.Fatalf("unexpected granted response: %+v", resp)
	}
}

func TestSessionFileTruncationAndValidation(t *testing.T) {
	store, workspace, sessionID := newSessionFileTestStore(t)
	srv := &serveServer{store: store}

	// Build a file that crosses the 512 KiB boundary in the middle of a 4-byte UTF-8 rune.
	large := strings.Repeat("a", sessionFileMaxBytes-1) + "🎉tail"
	largeFile := filepath.Join(workspace, "large.txt")
	must.NoErr(t, os.WriteFile(largeFile, []byte(large), 0o644))

	rr := requestSessionFile(srv, http.MethodGet, sessionID, largeFile)
	webtest.Status(t, rr, http.StatusOK, "large file")
	var resp sessionFileResponse
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	if resp.Kind != "text" || !resp.Truncated || len(resp.Content) != sessionFileMaxBytes-1 {
		t.Fatalf("unexpected truncated response: kind=%q truncated=%v len=%d", resp.Kind, resp.Truncated, len(resp.Content))
	}

	webtest.Status(t, requestSessionFile(srv, http.MethodPost, sessionID, largeFile), http.StatusMethodNotAllowed, "POST")
	webtest.Status(t, requestSessionFile(srv, http.MethodGet, sessionID, ""), http.StatusBadRequest, "empty path")
	webtest.Status(t, requestSessionFile(srv, http.MethodGet, "missing-session", largeFile), http.StatusNotFound, "missing session")
}
