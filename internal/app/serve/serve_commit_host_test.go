package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

// Keep real runtime/skill observation and HTTP routing covered in root; the
// extracted component tests supply these observations through a fake Host.
func TestCommitHostPreservesRuntimeActivityBlockers(t *testing.T) {
	for _, activity := range []string{"response", "skill"} {
		for _, owner := range []string{"current session", "same checkout", "different checkout"} {
			t.Run(activity+"/"+owner, func(t *testing.T) {
				ctx := context.Background()
				store := sessiontest.New(t)
				dir := newCommitRepoForTest(t)
				must.NoErr(t, store.Create(ctx, &session.Session{ID: "commit-session", CWD: dir}))
				id := "commit-session"
				if owner != "current session" {
					id = "other-session"
					otherDir := dir
					if owner == "different checkout" {
						otherDir = newEmptyGitRepoForTest(t)
					}
					must.NoErr(t, store.Create(ctx, &session.Session{ID: id, Name: "Other work", CWD: otherDir}))
				}
				mgr := newServeSessionManager(time.Minute, 10, nil)
				t.Cleanup(mgr.Close)
				srv := &serveServer{store: store, sessionMgr: mgr}
				finish := func() {}
				if activity == "response" {
					rt := &serveRuntime{}
					state := &runtimeInterruptState{}
					rt.setActiveInterrupt(state)
					putTestSession(mgr, id, rt)
					finish = func() { rt.clearActiveInterrupt(state) }
				} else {
					run := &serveSkillRun{SessionID: id, Status: "running"}
					srv.skillRuns = map[string]*serveSkillRun{"skill": run}
					finish = func() { run.Status = "succeeded" }
				}
				status := func() *httptest.ResponseRecorder {
					rr := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/commit-session/commit/status", nil))
					return rr
				}
				rr := status()
				if owner == "different checkout" {
					webtest.Status(t, rr, http.StatusOK, "unrelated checkout blocked")
				} else {
					if rr.Code != http.StatusConflict {
						t.Fatalf("status = %d, want conflict: %s", rr.Code, rr.Body.String())
					}
					var body struct{ Error struct{ Message string } }
					must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &body))
					want := "an active response"
					if activity == "skill" {
						want = "an active skill run"
					}
					if !strings.Contains(body.Error.Message, want) {
						t.Fatalf("missing activity %q: %s", want, body.Error.Message)
					}
					if owner == "same checkout" {
						for _, want := range []string{"another session", "Other work", id, "sharing this checkout"} {
							if !strings.Contains(body.Error.Message, want) {
								t.Errorf("missing %q: %s", want, body.Error.Message)
							}
						}
					} else if !strings.Contains(body.Error.Message, "this session has") {
						t.Fatalf("incorrect blocker: %s", body.Error.Message)
					}
				}
				finish()
				if rr = status(); rr.Code != http.StatusOK {
					t.Fatalf("completed activity still blocks: %d %s", rr.Code, rr.Body.String())
				}
			})
		}
	}
}
