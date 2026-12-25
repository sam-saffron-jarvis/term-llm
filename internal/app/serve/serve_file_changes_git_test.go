package serve

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/filechanges"
	"github.com/term-llm/term-llm/internal/filetrack"
	"github.com/term-llm/term-llm/internal/gitdiff"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
	"github.com/term-llm/term-llm/internal/worktree"
)

func TestSessionFileChangesGitScopes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newGitRepoForBindingTest(t)
	path := filepath.Join(repo, "scope-test.md")
	must.NoErr(t, os.WriteFile(path, []byte("staged\n"), 0o644))
	runGitForBindingTest(t, repo, "add", "scope-test.md")
	must.NoErr(t, os.WriteFile(path, []byte("working\nextra\n"), 0o644))

	sessions := sessiontest.New(t)
	must.NoErr(t, sessions.Create(ctx, &session.Session{ID: "git-session", CWD: repo, CreatedAt: time.Now(), UpdatedAt: time.Now()}))
	files, err := filetrack.Open(filepath.Join(t.TempDir(), "files.db"), filetrack.Options{})
	must.NoErr(t, err)
	t.Cleanup(func() { files.Close() })
	srv := &serveServer{store: sessions, fileTrackStoreFn: func() *filetrack.Store { return files }}

	for _, tc := range []struct {
		scope string
		adds  float64
		dels  float64
	}{
		{scope: filechanges.ScopeStaged, adds: 1, dels: 0},
		{scope: filechanges.ScopeUnstaged, adds: 2, dels: 1},
		{scope: filechanges.ScopeUncommitted, adds: 2, dels: 0},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			code, body := getSessionPath(t, srv, "/v1/sessions/git-session/file-changes?scope="+tc.scope)
			if code != http.StatusOK || body["git"] != true || body["scope"] != tc.scope {
				t.Fatalf("list status=%d body=%#v", code, body)
			}
			changes := body["file_changes"].([]any)
			if len(changes) != 1 {
				t.Fatalf("changes = %#v", changes)
			}
			change := changes[0].(map[string]any)
			if change["path"] != path || change["adds"] != tc.adds || change["dels"] != tc.dels || change["content_available"] != true {
				t.Fatalf("change = %#v, want path %q +%v -%v with content", change, path, tc.adds, tc.dels)
			}

			code, diff := getSessionPath(t, srv, "/v1/sessions/git-session/file-changes/diff?scope="+tc.scope+"&path="+path)
			if code != http.StatusOK || diff["kind"] == nil || diff["content_available"] != true {
				t.Fatalf("diff status=%d body=%#v", code, diff)
			}

			req := httptest.NewRequest(http.MethodGet, "/v1/sessions/git-session/file-changes/content?scope="+tc.scope+"&path="+path+"&side=after", nil)
			rr := webtest.Serve(srv.handleSessionByID, req)
			want := "working\nextra\n"
			if tc.scope == filechanges.ScopeStaged {
				want = "staged\n"
			}
			if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != "text/plain; charset=utf-8" || rr.Body.String() != want {
				t.Fatalf("content status=%d type=%q body=%q want=%q", rr.Code, rr.Header().Get("Content-Type"), rr.Body.String(), want)
			}
		})
	}

	for _, target := range []string{
		"/v1/sessions/git-session/file-changes/content?scope=staged&path=" + path + "&side=before",
		"/v1/sessions/git-session/file-changes/content?scope=uncommitted&path=" + filepath.Join(t.TempDir(), "outside.md") + "&side=after",
	} {
		code, _ := getSessionPath(t, srv, target)
		want := http.StatusBadRequest
		if strings.Contains(target, "outside.md") {
			want = http.StatusNotFound
		}
		if code != want {
			t.Fatalf("%s status=%d want=%d", target, code, want)
		}
	}
}

func TestSessionGitRepoUsesBoundWorktreeCheckout(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ctx := context.Background()
	srv, store := newServeProjectTestServer(t)
	mainRepo := newGitRepoForBindingTest(t)
	project := &session.Project{Name: "Worktree project", CanonicalDir: mainRepo}
	must.NoErr(t, store.CreateProject(ctx, project))
	managed, err := worktree.Create(ctx, mainRepo, worktree.CreateOptions{Name: "diff-scope"})
	must.NoErr(t, err)

	mainOnly := filepath.Join(mainRepo, "main-only.txt")
	worktreeOnly := filepath.Join(managed.Dir, "worktree-only.txt")
	must.NoErr(t, os.WriteFile(mainOnly, []byte("main\n"), 0o644))
	must.NoErr(t, os.WriteFile(worktreeOnly, []byte("worktree\n"), 0o644))
	now := time.Now()
	sess := &session.Session{
		ID: "worktree-session", ProjectID: project.ID, CWD: managed.Dir, WorktreeDir: managed.Dir,
		CreatedAt: now, UpdatedAt: now,
	}
	must.NoErr(t, store.Create(ctx, sess))

	repo, ok := srv.fileChangesFeature().SessionGitRepo(ctx, sess.ID)
	if !ok {
		t.Fatal("bound worktree was not recognized as a Git checkout")
	}
	changes, err := repo.List(ctx, gitdiff.ScopeUncommitted)
	must.NoErr(t, err)
	if len(changes) != 1 || changes[0].Path != worktreeOnly {
		t.Fatalf("worktree changes = %#v, want only %q", changes, worktreeOnly)
	}
}

func TestSessionFileChangesRejectGitScopeOutsideRepository(t *testing.T) {
	srv, _ := newFileChangesTestServer(t)
	srv.startupDir = t.TempDir()
	code, _ := getSessionPath(t, srv, "/v1/sessions/sess-1/file-changes?scope=staged")
	if code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", code)
	}
}
