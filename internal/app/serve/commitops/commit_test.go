package commitops

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/gitcommit"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func commitAPIGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}
func commitAPIServer(t *testing.T) (*Component, session.Store, string) {
	t.Helper()
	dir := newCommitRepoForTest(t)
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	must.NoErr(t, err)
	sess := &session.Session{ID: "commit-session", Provider: "test", Model: "test", CWD: dir, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	must.NoErr(t, store.Create(context.Background(), sess))
	t.Cleanup(func() { store.Close() })
	return New(&testHost{store: store}, nil), store, dir
}
func decodeBody[T any](t *testing.T, rr *httptest.ResponseRecorder) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(rr.Body.Bytes(), &value); err != nil {
		t.Fatalf("decode %d %s: %v", rr.Code, rr.Body.String(), err)
	}
	return value
}

func TestCommitStatusStageAndIdempotentOperation(t *testing.T) {
	t.Parallel()
	srv, _, dir := commitAPIServer(t)
	must.NoErr(t, os.WriteFile(filepath.Join(dir, "base.txt"), []byte("changed\n"), 0644))
	rr := httptest.NewRecorder()
	srv.HandleCommitStatus(rr, httptest.NewRequest(http.MethodGet, "/", nil), "commit-session")
	webtest.Status(t, rr, http.StatusOK)
	state := decodeBody[gitcommit.RepositoryState](t, rr)
	if len(state.Unstaged) != 1 || len(state.Staged) != 0 {
		t.Fatalf("state=%+v", state)
	}
	body := fmt.Sprintf(`{"mode":"all","expected_status_token":%q,"expected_fingerprint":%s}`, state.StatusToken, commitTestJSON(state.Fingerprint))
	req := webtest.JSON(http.MethodPost, "/", body)
	rr = httptest.NewRecorder()
	srv.HandleCommitStage(rr, req, "commit-session")
	webtest.Status(t, rr, http.StatusOK, "stage")
	staged := decodeBody[gitcommit.RepositoryState](t, rr)
	opBody := fmt.Sprintf(`{"message":"Change base","expected_fingerprint":%s}`, commitTestJSON(staged.Fingerprint))
	start := func(message string) *httptest.ResponseRecorder {
		request := webtest.JSON(http.MethodPost, "/", message)
		request.Header.Set("Idempotency-Key", "same-key")
		rec := httptest.NewRecorder()
		srv.HandleCreateCommitOperation(rec, request, "commit-session")
		return rec
	}
	first := start(opBody)
	webtest.Status(t, first, http.StatusAccepted, "operation")
	created := decodeBody[serveCommitOperation](t, first)
	waitForCommitOperations(t, srv)
	get := httptest.NewRecorder()
	srv.HandleGetCommitOperation(get, httptest.NewRequest(http.MethodGet, "/", nil), "commit-session", created.ID)
	finished := decodeBody[serveCommitOperation](t, get)
	if finished.Status != "succeeded" || finished.Result == nil {
		t.Fatalf("finished=%+v", finished)
	}
	replay := start(opBody)
	same := decodeBody[serveCommitOperation](t, replay)
	if same.ID != created.ID {
		t.Fatalf("replay created %q, want %q", same.ID, created.ID)
	}
	mismatch := start(strings.Replace(opBody, "Change base", "Different", 1))
	webtest.Status(t, mismatch, http.StatusConflict, "mismatch")
}

func TestCommitOperationRejectsStaleFingerprint(t *testing.T) {
	t.Parallel()
	srv, _, dir := commitAPIServer(t)
	must.NoErr(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0644))
	repo, _ := gitcommit.Open(context.Background(), dir)
	state, _ := repo.Inspect(context.Background())
	staged, _ := repo.Stage(context.Background(), gitcommit.StageRequest{Mode: gitcommit.StageAll, StatusToken: state.StatusToken}, state.Fingerprint)
	must.NoErr(t, os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b"), 0644))
	commitAPIGit(t, dir, "add", "b.txt")
	body := fmt.Sprintf(`{"message":"Stale","expected_fingerprint":%s}`, commitTestJSON(staged.Fingerprint))
	req := webtest.JSON(http.MethodPost, "/", body)
	req.Header.Set("Idempotency-Key", "stale")
	rr := httptest.NewRecorder()
	srv.HandleCreateCommitOperation(rr, req, "commit-session")
	created := decodeBody[serveCommitOperation](t, rr)
	waitForCommitOperations(t, srv)
	get := httptest.NewRecorder()
	srv.HandleGetCommitOperation(get, httptest.NewRequest(http.MethodGet, "/", nil), "commit-session", created.ID)
	op := decodeBody[serveCommitOperation](t, get)
	if op.Status != "failed" || op.ErrorKind != gitcommit.ErrStale {
		t.Fatalf("op=%+v", op)
	}
}
func commitTestJSON(v any) string { data, _ := json.Marshal(v); return string(data) }

func waitForCommitOperations(t *testing.T, srv *Component) {
	t.Helper()
	done := make(chan struct{})
	go func() { srv.commitOperationsWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("commit operations did not finish")
	}
}
