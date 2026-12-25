package commitops

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/gitcommit"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestCommitPublishOperationLifecycle(t *testing.T) {
	t.Parallel()
	srv, store, dir := commitAPIServer(t)
	remote := t.TempDir()
	commitAPIGit(t, remote, "init", "--bare", "-q")
	commitAPIGit(t, dir, "remote", "add", "origin", remote)
	preview := httptest.NewRecorder()
	srv.HandleCommitPublishPlan(preview, httptest.NewRequest(http.MethodGet, "/?kind=push", nil), "commit-session")
	webtest.Status(t, preview, http.StatusOK, "preview")
	plan := decodeBody[gitcommit.PublishPlan](t, preview)
	body := commitTestJSON(commitOperationBody{Kind: "push", Publish: &gitcommit.PublishRequest{Plan: plan, Branch: plan.Target}})
	start := func(payload, key string) *httptest.ResponseRecorder {
		req := webtest.JSON(http.MethodPost, "/", payload)
		req.Header.Set("Idempotency-Key", key)
		rr := httptest.NewRecorder()
		srv.HandleCreateCommitOperation(rr, req, "commit-session")
		return rr
	}
	rr := start(body, "publish-key")
	webtest.Status(t, rr, http.StatusAccepted, "create")
	initial := decodeBody[serveCommitOperation](t, rr)
	srv.commitOperationsWG.Wait()
	rr = httptest.NewRecorder()
	srv.HandleGetCommitOperation(rr, httptest.NewRequest(http.MethodGet, "/", nil), "commit-session", initial.ID)
	finished := decodeBody[serveCommitOperation](t, rr)
	if finished.Status != "succeeded" || finished.Kind != "push" || finished.Result != nil || finished.PublishResult == nil || !finished.PublishResult.Pushed {
		t.Fatalf("finished: %+v", finished)
	}
	replay := decodeBody[serveCommitOperation](t, start(body, "publish-key"))
	if replay.ID != initial.ID {
		t.Fatal("duplicate publish operation")
	}
	webtest.Status(t, start(strings.Replace(body, `"kind":"push"`, `"kind":"pr"`, 1), "publish-key"), http.StatusConflict, "key mismatch")
	// Persisted remote results survive a server restart, just like local commits.
	restarted := New(&testHost{store: store}, nil)
	rr = httptest.NewRecorder()
	restarted.HandleGetCommitOperation(rr, httptest.NewRequest(http.MethodGet, "/", nil), "commit-session", initial.ID)
	recovered := decodeBody[serveCommitOperation](t, rr)
	if recovered.PublishResult == nil || !recovered.PublishResult.Pushed || recovered.Kind != "push" {
		t.Fatalf("recovered: %+v", recovered)
	}
	// A publish also participates in checkout admission (including sibling sessions).
	srv.commitMu.Lock()
	srv.commitOperations[operationMapKey("commit-session", initial.ID)].Status = "running"
	srv.commitMu.Unlock()
	if !srv.ActiveForSession(context.Background(), "commit-session") {
		t.Fatal("publish did not block session work")
	}
}

func TestCommitPublishRejectsInvalidKinds(t *testing.T) {
	t.Parallel()
	srv, _, _ := commitAPIServer(t)
	for _, body := range []string{`{"kind":"pr"}`, `{"kind":"push"}`, `{"kind":"bogus","publish":{}}`, `{"publish":{}}`} {
		req := webtest.JSON(http.MethodPost, "/", body)
		req.Header.Set("Idempotency-Key", "bad-request")
		rr := httptest.NewRecorder()
		srv.HandleCreateCommitOperation(rr, req, "commit-session")
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", body, rr.Code, rr.Body.String())
		}
	}
	rr := httptest.NewRecorder()
	srv.HandleCommitPublishPlan(rr, httptest.NewRequest(http.MethodGet, "/?kind=other", nil), "commit-session")
	webtest.Status(t, rr, http.StatusBadRequest, "invalid preview")
}
