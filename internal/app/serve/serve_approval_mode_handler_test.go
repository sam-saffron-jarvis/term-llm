package serve

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestHandleSessionApprovalModeReportsAndChangesRuntimePolicy(t *testing.T) {
	approval := tools.NewApprovalManager(tools.NewToolPermissions())
	approval.SetPolicyReviewFunc(func(context.Context, tools.PolicyReviewRequest) (tools.PolicyDecision, error) {
		return tools.PolicyDecision{Allowed: true}, nil
	}, nil)
	approval.SetApprovalMode(tools.ModeAuto)
	manager := newServeSessionManager(time.Minute, 10, nil)
	defer manager.Close()
	runtime := &serveRuntime{
		approvalDefault: tools.ModeAuto,
		toolMgr:         &tools.ToolManager{ApprovalMgr: approval},
	}
	putTestSession(manager, "approval-session", runtime)
	server := &serveServer{sessionMgr: manager}

	get := webtest.Serve(server.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/approval-session/runtime/approvals", nil))
	if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), `"default_mode":"auto"`) || !strings.Contains(get.Body.String(), `"effective_mode":"auto"`) || !strings.Contains(get.Body.String(), `"controls_available":true`) {
		t.Fatalf("GET status/body = %d %s", get.Code, get.Body.String())
	}

	request := webtest.JSON(http.MethodPost, "/v1/sessions/approval-session/runtime/approvals", `{"mode":"yolo"}`)
	post := webtest.Serve(server.handleSessionByID, request)
	if post.Code != http.StatusOK || approval.ApprovalMode() != tools.ModeYolo || !strings.Contains(post.Body.String(), `"requested_mode":"yolo"`) {
		t.Fatalf("POST status/body/mode = %d %s %s", post.Code, post.Body.String(), approval.ApprovalMode())
	}
}

func TestHandleSessionApprovalModeKeepsChildrenInherited(t *testing.T) {
	parent := tools.NewApprovalManager(tools.NewToolPermissions())
	parent.SetApprovalMode(tools.ModeAuto)
	parent.SetPolicyReviewFunc(func(context.Context, tools.PolicyReviewRequest) (tools.PolicyDecision, error) {
		return tools.PolicyDecision{Allowed: true}, nil
	}, nil)
	child := tools.NewApprovalManager(tools.NewToolPermissions())
	must.NoErr(t, child.SetParent(parent))
	grandchild := tools.NewApprovalManager(tools.NewToolPermissions())
	must.NoErr(t, grandchild.SetParent(child))
	manager := newServeSessionManager(time.Minute, 10, nil)
	defer manager.Close()
	server := &serveServer{sessionMgr: manager, approvalDefault: tools.ModeAuto}
	for id, approval := range map[string]*tools.ApprovalManager{"child": child, "grandchild": grandchild} {
		putTestSession(manager, id, &serveRuntime{
			approvalDefault: tools.ModeAuto, toolMgr: &tools.ToolManager{ApprovalMgr: approval},
		})
		get := httptest.NewRecorder()
		server.handleSessionApprovalMode(get, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+id+"/runtime/approvals", nil), id)
		if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), `"controls_available":false`) || !strings.Contains(get.Body.String(), `"effective_mode":"auto"`) {
			t.Fatalf("%s GET = %d %s", id, get.Code, get.Body.String())
		}
		for _, mode := range []string{"prompt", "auto", "yolo"} {
			post := httptest.NewRecorder()
			req := webtest.JSON(http.MethodPost, "/v1/sessions/"+id+"/runtime/approvals", `{"mode":"`+mode+`"}`)
			server.handleSessionApprovalMode(post, req, id)
			if post.Code != http.StatusConflict || !strings.Contains(post.Body.String(), "inherited") {
				t.Fatalf("%s POST %s = %d %s", id, mode, post.Code, post.Body.String())
			}
		}
	}
	parent.SetApprovalMode(tools.ModePrompt)
	if child.ApprovalMode() != tools.ModePrompt || grandchild.ApprovalMode() != tools.ModePrompt {
		t.Fatal("a rejected override pinned a child mode instead of following the parent")
	}
}

func TestHandleSessionApprovalModeRejectsColdDelegatedOverride(t *testing.T) {
	store := sessiontest.New(t)
	must.NoErr(t, store.Create(context.Background(), &session.Session{ID: "parent", Provider: "mock", Model: "mock"}))
	must.NoErr(t, store.Create(context.Background(), &session.Session{ID: "cold-child", ParentID: "parent", Provider: "mock", Model: "mock"}))
	created := 0
	manager := newServeSessionManager(time.Minute, 10, func(context.Context) (*serveRuntime, error) {
		created++
		return &serveRuntime{}, nil
	})
	defer manager.Close()
	server := &serveServer{store: store, sessionMgr: manager, approvalDefault: tools.ModeAuto}
	response := httptest.NewRecorder()
	request := webtest.JSON(http.MethodPost, "/v1/sessions/cold-child/runtime/approvals", `{"mode":"yolo"}`)
	server.handleSessionApprovalMode(response, request, "cold-child")
	if response.Code != http.StatusConflict || created != 0 {
		t.Fatalf("POST = %d %s; created %d runtimes", response.Code, response.Body.String(), created)
	}
}

func TestHandleSessionApprovalModeReportsUnavailableWithoutManagedTools(t *testing.T) {
	manager := newServeSessionManager(time.Minute, 10, nil)
	defer manager.Close()
	eng := engine.NewEngine(nil, engine.NewToolRegistry())
	eng.Tools().Register(webCapabilityTestTool{name: tools.AskUserToolName})
	approval := tools.NewApprovalManager(tools.NewToolPermissions())
	putTestSession(manager, "tool-less-session", &serveRuntime{
		engine: eng, toolMgr: &tools.ToolManager{ApprovalMgr: approval}, approvalDefault: tools.ModeAuto,
	})
	server := &serveServer{sessionMgr: manager}

	path := "/v1/sessions/tool-less-session/runtime/approvals"
	response := webtest.Serve(server.handleSessionByID, httptest.NewRequest(http.MethodGet, path, nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"controls_available":false`) ||
		!strings.Contains(response.Body.String(), `"approval_actions":false`) {
		t.Fatalf("GET status/body = %d %s", response.Code, response.Body.String())
	}

	response = webtest.Serve(server.handleSessionByID, webtest.JSON(http.MethodPost, path, `{"mode":"auto"}`))
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "no approval-managed tools") {
		t.Fatalf("POST status/body = %d %s", response.Code, response.Body.String())
	}
}

func TestHandleSessionApprovalModeMaterializesColdRuntime(t *testing.T) {
	created := 0
	manager := newServeSessionManager(time.Minute, 10, func(context.Context) (*serveRuntime, error) {
		created++
		approval := tools.NewApprovalManager(tools.NewToolPermissions())
		approval.SetPolicyReviewFunc(func(context.Context, tools.PolicyReviewRequest) (tools.PolicyDecision, error) {
			return tools.PolicyDecision{Allowed: true}, nil
		}, nil)
		approval.SetApprovalMode(tools.ModeAuto)
		return &serveRuntime{
			approvalDefault: tools.ModeAuto,
			toolMgr:         &tools.ToolManager{ApprovalMgr: approval},
		}, nil
	})
	defer manager.Close()
	server := &serveServer{sessionMgr: manager}

	response := webtest.Serve(server.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/cold-session/runtime/approvals", nil))
	if response.Code != http.StatusOK || created != 1 || !strings.Contains(response.Body.String(), `"effective_mode":"auto"`) {
		t.Fatalf("status/created/body = %d %d %s", response.Code, created, response.Body.String())
	}
}

func TestHandleSessionApprovalModeColdRuntimeUsesBootModeNotPersistedSession(t *testing.T) {
	store := sessiontest.New(t)
	const sessionID = "cold-boot-policy"
	must.NoErr(t, store.Create(context.Background(), &session.Session{
		ID: sessionID, Provider: "mock", Model: "mock", ApprovalMode: session.ApprovalModePrompt,
	}))
	manager := newServeSessionManager(time.Minute, 10, func(context.Context) (*serveRuntime, error) {
		approval := tools.NewApprovalManager(tools.NewToolPermissions())
		approval.SetPolicyReviewFunc(func(context.Context, tools.PolicyReviewRequest) (tools.PolicyDecision, error) {
			return tools.PolicyDecision{Allowed: true}, nil
		}, nil)
		approval.SetApprovalMode(tools.ModeAuto)
		return &serveRuntime{
			approvalDefault: tools.ModeAuto,
			toolMgr:         &tools.ToolManager{ApprovalMgr: approval},
		}, nil
	})
	defer manager.Close()
	server := &serveServer{sessionMgr: manager, store: store, approvalDefault: tools.ModeAuto}

	response := webtest.Serve(server.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sessionID+"/runtime/approvals", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"default_mode":"auto"`) || !strings.Contains(response.Body.String(), `"effective_mode":"auto"`) {
		t.Fatalf("status/body = %d %s", response.Code, response.Body.String())
	}
}

func TestHandleSessionApprovalModeUnavailableForYoloLaunch(t *testing.T) {
	created := 0
	manager := newServeSessionManager(time.Minute, 10, func(context.Context) (*serveRuntime, error) {
		created++
		return &serveRuntime{}, nil
	})
	defer manager.Close()
	server := &serveServer{sessionMgr: manager, approvalDefault: tools.ModeYolo}

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		request := webtest.JSON(method, "/v1/sessions/yolo-session/runtime/approvals", `{"mode":"prompt"}`)
		response := webtest.Serve(server.handleSessionByID, request)
		if response.Code != http.StatusNotFound {
			t.Fatalf("%s status/body = %d %s", method, response.Code, response.Body.String())
		}
	}
	if created != 0 {
		t.Fatalf("Yolo approval controls materialized %d runtimes, want 0", created)
	}
}

func TestHandleSessionApprovalModeDoesNotWaitForActiveTurnLock(t *testing.T) {
	approval := tools.NewApprovalManager(tools.NewToolPermissions())
	approval.SetApprovalMode(tools.ModeYolo)
	manager := newServeSessionManager(time.Minute, 10, nil)
	defer manager.Close()
	runtime := &serveRuntime{toolMgr: &tools.ToolManager{ApprovalMgr: approval}}
	putTestSession(manager, "active-session", runtime)
	server := &serveServer{sessionMgr: manager}

	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		request := webtest.JSON(http.MethodPost, "/v1/sessions/active-session/runtime/approvals", `{"mode":"prompt"}`)
		response := webtest.Serve(server.handleSessionByID, request)
		done <- response
	}()
	select {
	case response := <-done:
		if response.Code != http.StatusOK || approval.ApprovalMode() != tools.ModePrompt {
			t.Fatalf("status/body/mode = %d %s %s", response.Code, response.Body.String(), approval.ApprovalMode())
		}
	case <-time.After(time.Second):
		t.Fatal("approval mode change waited for the active turn lock")
	}
}

func TestHandleSessionApprovalModeDoesNotPersistRuntimeOverride(t *testing.T) {
	store := sessiontest.New(t)
	sess := &session.Session{ID: "runtime-approval", Provider: "mock", Model: "mock", ApprovalMode: session.ApprovalModePrompt}
	must.NoErr(t, store.Create(context.Background(), sess))
	approval := tools.NewApprovalManager(tools.NewToolPermissions())
	manager := newServeSessionManager(time.Minute, 10, nil)
	defer manager.Close()
	putTestSession(manager, sess.ID, &serveRuntime{toolMgr: &tools.ToolManager{ApprovalMgr: approval}})
	server := &serveServer{sessionMgr: manager, store: store}

	request := webtest.JSON(http.MethodPost, "/v1/sessions/"+sess.ID+"/runtime/approvals", `{"mode":"yolo"}`)
	response := webtest.Serve(server.handleSessionByID, request)
	if response.Code != http.StatusOK || approval.ApprovalMode() != tools.ModeYolo {
		t.Fatalf("status/body/mode = %d %s %s", response.Code, response.Body.String(), approval.ApprovalMode())
	}
	persisted, err := store.Get(context.Background(), sess.ID)
	if err != nil || persisted.ApprovalMode != session.ApprovalModePrompt {
		t.Fatalf("persisted mode = %v, %v; want unchanged prompt", persisted, err)
	}
}

func TestHandleSessionStateDoesNotRestorePersistedApprovalPolicy(t *testing.T) {
	store := sessiontest.New(t)
	sess := &session.Session{ID: "cold-policy", Provider: "mock", Model: "mock", ApprovalMode: session.ApprovalModePrompt}
	must.NoErr(t, store.Create(context.Background(), sess))
	server := &serveServer{store: store, approvalDefault: tools.ModeAuto}
	response := httptest.NewRecorder()
	server.handleSessionState(response, httptest.NewRequest(http.MethodGet, "/v1/sessions/cold-policy/state", nil), sess.ID)
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), `"approval_policy"`) {
		t.Fatalf("status/body = %d %s", response.Code, response.Body.String())
	}
}

func TestHandleSessionStateOmitsApprovalPolicyForYoloLaunch(t *testing.T) {
	approval := tools.NewApprovalManager(tools.NewToolPermissions())
	approval.SetApprovalMode(tools.ModeYolo)
	manager := newServeSessionManager(time.Minute, 10, nil)
	defer manager.Close()
	putTestSession(manager, "yolo-state", &serveRuntime{
		approvalDefault: tools.ModeYolo,
		toolMgr:         &tools.ToolManager{ApprovalMgr: approval},
	})
	server := &serveServer{sessionMgr: manager, approvalDefault: tools.ModeYolo}
	response := httptest.NewRecorder()
	server.handleSessionState(response, httptest.NewRequest(http.MethodGet, "/v1/sessions/yolo-state/state", nil), "yolo-state")
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), `"approval_policy"`) {
		t.Fatalf("status/body = %d %s", response.Code, response.Body.String())
	}
}

func TestHandleSessionApprovalModeRejectsAutoWithoutGuardian(t *testing.T) {
	approval := tools.NewApprovalManager(tools.NewToolPermissions())
	manager := newServeSessionManager(time.Minute, 10, nil)
	defer manager.Close()
	putTestSession(manager, "approval-session", &serveRuntime{
		toolMgr: &tools.ToolManager{ApprovalMgr: approval},
	})
	server := &serveServer{sessionMgr: manager}
	request := webtest.JSON(http.MethodPost, "/v1/sessions/approval-session/runtime/approvals", `{"mode":"auto"}`)
	response := webtest.Serve(server.handleSessionByID, request)
	if response.Code != http.StatusConflict || approval.ApprovalMode() != tools.ModePrompt {
		t.Fatalf("status/body/mode = %d %s %s", response.Code, response.Body.String(), approval.ApprovalMode())
	}
}
