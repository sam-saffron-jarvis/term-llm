package serve

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestServeRejectsNewUnsafeSessionIDs(t *testing.T) {
	for _, endpoint := range []struct {
		path   string
		body   string
		handle func(*serveServer, http.ResponseWriter, *http.Request)
	}{
		{"/v1/responses", `{"input":"hello"}`, (*serveServer).handleResponses},
		{"/v1/chat/completions", `{"messages":[{"role":"user","content":"hello"}]}`, (*serveServer).handleChatCompletions},
		{"/v1/messages", `{"model":"mock","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`, (*serveServer).handleAnthropicMessages},
	} {
		for _, header := range []string{"X-Term-LLM-Session-ID", "session_id"} {
			for _, id := range []string{"chat/session", `chat\session`, ".", "..", "session\x00id"} {
				t.Run(endpoint.path+"/"+header+"/"+id, func(t *testing.T) {
					created := 0
					manager := newServeSessionManager(time.Minute, 10, func(context.Context) (*serveRuntime, error) {
						created++
						return nil, fmt.Errorf("unexpected runtime creation")
					})
					defer manager.Close()
					srv := &serveServer{sessionMgr: manager}
					req := webtest.JSON(http.MethodPost, endpoint.path, endpoint.body)
					req.Header.Set(header, id)
					rr := httptest.NewRecorder()
					endpoint.handle(srv, rr, req)
					if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "session ID") {
						t.Fatalf("status/body = %d %s, want invalid session ID", rr.Code, rr.Body.String())
					}
					if created != 0 {
						t.Fatalf("invalid ID created %d runtimes", created)
					}
				})
			}
		}
	}
}

func TestServeContinuesExistingUnsafeSessionID(t *testing.T) {
	store := sessiontest.New(t)
	legacy := &session.Session{ID: "chat/session", Provider: "mock", ProviderKey: "mock", Model: "mock-model"}
	must.NoErr(t, store.Create(context.Background(), legacy))
	provider := mockprovider.NewMockProvider("mock").AddTextResponse("ok")
	manager := newServeSessionManager(time.Minute, 10, func(context.Context) (*serveRuntime, error) {
		return &serveRuntime{provider: provider, engine: engine.NewEngine(provider, nil), defaultModel: "mock-model"}, nil
	})
	defer manager.Close()
	srv := &serveServer{sessionMgr: manager, store: store}
	req := webtest.JSON(http.MethodPost, "/v1/responses", `{"input":"hello"}`)
	req.Header.Set("X-Term-LLM-Session-ID", legacy.ID)
	rr := webtest.Serve(srv.handleResponses, req)
	webtest.Status(t, rr, http.StatusOK)
	if len(provider.Requests) != 1 {
		t.Fatalf("provider requests = %d", len(provider.Requests))
	}
}

func TestHubLegacySessionNumberRoutes(t *testing.T) {
	store := sessiontest.New(t)
	legacy := &session.Session{ID: "chat/session", Provider: "mock", Model: "legacy-model"}
	must.NoErr(t, store.Create(context.Background(), legacy))
	message := session.NewMessage(legacy.ID, core.UserText("saved conversation"), -1)
	must.NoErr(t, store.AddMessage(context.Background(), legacy.ID, message))
	manager := newServeSessionManager(time.Minute, 10, func(context.Context) (*serveRuntime, error) {
		return nil, fmt.Errorf("read must not create a runtime")
	})
	defer manager.Close()
	srv := &serveServer{store: store, sessionMgr: manager}
	hub := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path = strings.TrimPrefix(r.URL.Path, "/chat")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			srv.handleSideQuestion(w, r)
		} else {
			srv.handleSessionByID(w, r)
		}
	})
	for _, path := range []string{
		fmt.Sprintf("/v1/sessions/%d/state", legacy.Number),
		fmt.Sprintf("/v1/sessions/%d/messages", legacy.Number),
		fmt.Sprintf("/api/sessions/%d/side-question", legacy.Number),
	} {
		t.Run(path, func(t *testing.T) {
			rr := webtest.Serve(hub.handleNodeProxy, httptest.NewRequest(http.MethodGet, "/node/alpha"+path, nil))
			webtest.Status(t, rr, http.StatusOK)
			if strings.HasSuffix(path, "/state") && !strings.Contains(rr.Body.String(), "legacy-model") {
				t.Fatalf("wrong session state: %s", rr.Body.String())
			}
			if strings.HasSuffix(path, "/messages") && !strings.Contains(rr.Body.String(), "saved conversation") {
				t.Fatalf("saved messages missing: %s", rr.Body.String())
			}
		})
	}
	rr := webtest.Serve(hub.handleNodeProxy, httptest.NewRequest(http.MethodGet, "/node/alpha/v1/sessions/chat%2Fsession/state", nil))
	webtest.Status(t, rr, http.StatusBadRequest, "encoded slash protection changed")
}

func TestServeSessionIDLookupFailureIsServerError(t *testing.T) {
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	must.NoErr(t, err)
	must.NoErr(t, store.Close())
	srv := &serveServer{store: store}
	for _, endpoint := range []struct {
		path   string
		body   string
		handle func(*serveServer, http.ResponseWriter, *http.Request)
	}{
		{"/v1/responses", `{"input":"hello"}`, (*serveServer).handleResponses},
		{"/v1/chat/completions", `{"messages":[{"role":"user","content":"hello"}]}`, (*serveServer).handleChatCompletions},
		{"/v1/messages", `{"model":"mock","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`, (*serveServer).handleAnthropicMessages},
	} {
		t.Run(endpoint.path, func(t *testing.T) {
			req := webtest.JSON(http.MethodPost, endpoint.path, endpoint.body)
			req.Header.Set("X-Term-LLM-Session-ID", "chat/session")
			rr := httptest.NewRecorder()
			endpoint.handle(srv, rr, req)
			if rr.Code != http.StatusInternalServerError || strings.Contains(rr.Body.String(), "database") {
				t.Fatalf("status/body = %d %s", rr.Code, rr.Body.String())
			}
		})
	}
}
