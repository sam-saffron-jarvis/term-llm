package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestHandleCreateWebSessionPersistsBlankWorkspaceSession(t *testing.T) {
	store := sessiontest.New(t)
	startupDir := t.TempDir()
	manager := newServeSessionManager(time.Minute, 4, func(context.Context) (*serveRuntime, error) {
		provider := mockprovider.NewMockProvider("mock")
		runtime := &serveRuntime{provider: provider, providerKey: "mock", defaultModel: "default", store: store}
		runtime.Touch()
		return runtime, nil
	})
	defer manager.Close()
	server := &serveServer{
		cfg: serveServerConfig{ui: true}, store: store, sessionMgr: manager, startupDir: startupDir,
	}
	body, err := json.Marshal(createWebSessionRequest{
		Model: "chosen-model", ReasoningEffort: "medium", UseDefaultWorkspace: true,
	})
	must.NoErr(t, err)
	request := webtest.JSON(http.MethodPost, "/v1/sessions", string(body))
	request.Header.Set("X-Term-LLM-UI-Version", "test")
	response := webtest.Serve(server.handleSessions, request)
	webtest.Status(t, response, http.StatusCreated)
	var payload struct {
		Session webSessionEntry `json:"session"`
	}
	must.NoErr(t, json.Unmarshal(response.Body.Bytes(), &payload))
	persisted, err := store.Get(context.Background(), payload.Session.ID)
	if err != nil || persisted == nil {
		t.Fatalf("persisted=%#v err=%v", persisted, err)
	}
	if persisted.MessageCount != 0 || persisted.Origin != session.OriginWeb || persisted.Model != "chosen-model" {
		t.Fatalf("blank session=%#v", persisted)
	}
	cwd, err := server.resolveShellCWD(context.Background(), persisted.ID)
	if err != nil || !sameServePath(cwd, startupDir) {
		t.Fatalf("shell cwd=%q err=%v, want %q", cwd, err, startupDir)
	}
}

func TestHandleCreateWebSessionRejectsNonUIRequest(t *testing.T) {
	server := &serveServer{store: &session.SQLiteStore{}, sessionMgr: newServeSessionManager(time.Minute, 1, nil)}
	defer server.sessionMgr.Close()
	response := webtest.Serve(server.handleSessions, webtest.JSON(http.MethodPost, "/v1/sessions", "{}"))
	webtest.Status(t, response, http.StatusForbidden)
}
