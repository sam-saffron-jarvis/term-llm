//go:build !windows && !plan9 && !js && !wasip1

package serve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	serveshell "github.com/term-llm/term-llm/internal/app/serve/shell"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
	"github.com/term-llm/term-llm/internal/tools"
	"github.com/term-llm/term-llm/internal/worktree"
)

type shellCreateResponse struct {
	ShellID string `json:"shell_id"`
	CWD     string `json:"cwd"`
	Created bool   `json:"created"`
}

func newShellTestServer(t *testing.T, requireAuth bool) (*serveServer, session.Store, string) {
	t.Helper()
	t.Setenv("SHELL", "/bin/sh")
	store := sessiontest.Open(t, t.TempDir()+"/sessions.db")
	cwd := t.TempDir()
	now := time.Now().UTC()
	must.NoErr(t, store.Create(context.Background(), &session.Session{
		ID: "shell-session", Provider: "test", Model: "test", Mode: session.ModeChat,
		Origin: session.OriginWeb, Status: session.StatusActive, CWD: cwd, CreatedAt: now, UpdatedAt: now,
	}))
	srv := &serveServer{
		cfg:   serveServerConfig{ui: true, basePath: "/ui", requireAuth: requireAuth, token: "secret"},
		store: store, startupDir: cwd,
	}
	srv.shutdownCh = make(chan struct{})
	srv.shellEndpoints = serveshell.NewEndpoints(serveshell.NewManager(time.Minute, srv.shellSessionExists))
	t.Cleanup(func() {
		srv.shellEndpoints.Close()
	})
	return srv, store, cwd
}

func shellJSONRequest(t *testing.T, client *http.Client, method, target, token string, body any) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		must.NoErr(t, err)
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, target, reader)
	must.NoErr(t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	must.NoErr(t, err)
	return resp
}

func decodeShellResponse[T any](t *testing.T, response *http.Response) T {
	t.Helper()
	defer response.Body.Close()
	var value T
	if err := json.NewDecoder(response.Body).Decode(&value); err != nil {
		t.Fatalf("decode status %d: %v", response.StatusCode, err)
	}
	return value
}

type shellSSEEvent struct {
	Event string
	Data  map[string]any
}

func readShellSSE(t *testing.T, reader *bufio.Reader) shellSSEEvent {
	t.Helper()
	event := shellSSEEvent{Data: map[string]any{}}
	for {
		line, err := reader.ReadString('\n')
		must.NoErr(t, err, "read SSE")
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if event.Event != "" {
				return event
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event: ") {
			event.Event = strings.TrimPrefix(line, "event: ")
		}
		if strings.HasPrefix(line, "data: ") {
			must.NoErr(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event.Data), "decode SSE data")
		}
	}
}

func TestServeShellHTTPCreateInputOutputResizeAttachDeleteAndStaleID(t *testing.T) {
	srv, _, cwd := newShellTestServer(t, true)
	ts := httptest.NewServer(srv.httpHandler())
	defer ts.Close()
	base := ts.URL + "/ui/v1/sessions/shell-session/shell"

	createdResp := shellJSONRequest(t, ts.Client(), http.MethodPost, base, "secret", map[string]any{"cols": 80, "rows": 24})
	if createdResp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(createdResp.Body)
		createdResp.Body.Close()
		t.Fatalf("create status=%d body=%s", createdResp.StatusCode, body)
	}
	created := decodeShellResponse[shellCreateResponse](t, createdResp)
	if !created.Created || created.ShellID == "" || created.CWD != cwd {
		t.Fatalf("create response = %+v, cwd %q", created, cwd)
	}

	attachedResp := shellJSONRequest(t, ts.Client(), http.MethodPost, base, "secret", map[string]any{"cols": 81, "rows": 25})
	attached := decodeShellResponse[shellCreateResponse](t, attachedResp)
	if attachedResp.StatusCode != http.StatusOK || attached.Created || attached.ShellID != created.ShellID {
		t.Fatalf("attach status=%d response=%+v", attachedResp.StatusCode, attached)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	streamURL := fmt.Sprintf("%s/stream?shell_id=%s&offset=0", base, created.ShellID)
	streamReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
	streamReq.Header.Set("Authorization", "Bearer secret")
	streamReq.Header.Set("Accept", "text/event-stream")
	streamResp, err := ts.Client().Do(streamReq)
	must.NoErr(t, err)
	defer streamResp.Body.Close()
	if streamResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(streamResp.Body)
		t.Fatalf("stream status=%d body=%s", streamResp.StatusCode, body)
	}
	reader := bufio.NewReader(streamResp.Body)
	if ready := readShellSSE(t, reader); ready.Event != "ready" || ready.Data["shell_id"] != created.ShellID {
		t.Fatalf("ready event = %+v", ready)
	}

	// Exercise the collaboration transition and command contract over the real
	// HTTP SSE stream, not only through direct state snapshots.
	manager, err := srv.shellEndpoints.Manager(srv.shellSessionExists)
	must.NoErr(t, err)
	shell, err := manager.Get("shell-session", created.ShellID)
	must.NoErr(t, err)
	shell.MarkCollaborationReady()
	controller := &serveCollaborativeShellController{manager: func() (*serveShellManager, error) { return srv.shellEndpoints.Manager(srv.shellSessionExists) }}
	sharedResult := make(chan tools.ShellResult, 1)
	sharedErr := make(chan error, 1)
	go func() {
		result, err := controller.Execute(ctx, "shell-session", tools.SharedShellArgs{
			Command: "printf '__shared_sse__\\n'", TimeoutSeconds: 3,
			ExpectedShellID: created.ShellID, OutputLimit: 1 << 20,
		})
		sharedResult <- result
		sharedErr <- err
	}()
	var sharedOutput strings.Builder
	started, finished := false, false
	for !finished || !strings.Contains(sharedOutput.String(), "__shared_sse__") {
		event := readShellSSE(t, reader)
		switch event.Event {
		case "output":
			data, decodeErr := base64.StdEncoding.DecodeString(fmt.Sprint(event.Data["data"]))
			must.NoErr(t, decodeErr)
			sharedOutput.Write(data)
		case "agent_command_started":
			_, hasStart := event.Data["start_offset"]
			started = event.Data["command_id"] != "" && hasStart
		case "agent_command_finished":
			end, hasEnd := event.Data["end_offset"].(float64)
			finished = event.Data["command_id"] != "" && hasEnd && end > 0 && event.Data["result_kind"] == "completed"
		}
	}
	result, err := <-sharedResult, <-sharedErr
	if err != nil || result.ExitCode != 0 || !strings.Contains(result.Stdout, "__shared_sse__") || !started || !finished {
		t.Fatalf("shared result=%+v err=%v started=%v finished=%v browser=%q", result, err, started, finished, sharedOutput.String())
	}

	resizeResp := shellJSONRequest(t, ts.Client(), http.MethodPost, base+"/resize", "secret", map[string]any{
		"shell_id": created.ShellID, "cols": 91, "rows": 37,
	})
	if resizeResp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(resizeResp.Body)
		t.Fatalf("resize status=%d body=%s", resizeResp.StatusCode, body)
	}
	resizeResp.Body.Close()

	command := "printf '__shell_pwd__%s\\n' \"$PWD\"; stty size; printf '__shell_'done'__\\n'\n"
	inputResp := shellJSONRequest(t, ts.Client(), http.MethodPost, base+"/input", "secret", map[string]any{
		"shell_id": created.ShellID, "data": base64.StdEncoding.EncodeToString([]byte(command)),
	})
	if inputResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(inputResp.Body)
		t.Fatalf("input status=%d body=%s", inputResp.StatusCode, body)
	}
	inputResp.Body.Close()

	var output strings.Builder
	var nextOffset int64
	for !strings.Contains(output.String(), "__shell_done__") {
		event := readShellSSE(t, reader)
		if event.Event != "output" {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(fmt.Sprint(event.Data["data"]))
		must.NoErr(t, err)
		output.Write(data)
		nextOffset = int64(event.Data["next_offset"].(float64))
	}
	if !strings.Contains(output.String(), "__shell_pwd__"+cwd) || !strings.Contains(output.String(), "37 91") {
		t.Fatalf("shell output did not use bound cwd/resize: %q", output.String())
	}
	if nextOffset <= 0 {
		t.Fatal("stream did not advance its monotonic offset")
	}

	deleteResp := shellJSONRequest(t, ts.Client(), http.MethodDelete, base, "secret", map[string]any{"shell_id": created.ShellID})
	if deleteResp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(deleteResp.Body)
		t.Fatalf("delete status=%d body=%s", deleteResp.StatusCode, body)
	}
	deleteResp.Body.Close()
	staleResp := shellJSONRequest(t, ts.Client(), http.MethodPost, base+"/input", "secret", map[string]any{
		"shell_id": created.ShellID, "data": base64.StdEncoding.EncodeToString([]byte("echo stale\n")),
	})
	defer staleResp.Body.Close()
	if staleResp.StatusCode != http.StatusConflict {
		body, _ := io.ReadAll(staleResp.Body)
		t.Fatalf("stale input status=%d body=%s", staleResp.StatusCode, body)
	}
}

func TestResolveShellCWDUsesPersistedProjectBindings(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ctx := context.Background()
	srv, store := newServeProjectTestServer(t)
	now := time.Now().UTC()

	root := newGitRepoForBindingTest(t)
	project := &session.Project{Name: "Shell project", CanonicalDir: root}
	must.NoErr(t, store.CreateProject(ctx, project))
	managed, err := worktree.Create(ctx, root, worktree.CreateOptions{Name: "shell-cwd"})
	must.NoErr(t, err)

	for _, tc := range []struct {
		name        string
		sessionID   string
		cwd         string
		worktreeDir string
	}{
		{name: "project root", sessionID: "shell-project-root", cwd: root},
		{name: "managed worktree", sessionID: "shell-project-worktree", cwd: managed.Dir, worktreeDir: managed.Dir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			persisted := &session.Session{
				ID: tc.sessionID, Provider: "mock", Model: "mock", Mode: session.ModeChat,
				Origin: session.OriginWeb, Status: session.StatusActive, CreatedAt: now, UpdatedAt: now,
			}
			must.NoErr(t, store.Create(ctx, persisted))
			must.NoErr(t, must.ErrOf(store.BindSessionWorkspace(ctx, tc.sessionID, session.SessionWorkspaceBinding{
				ProjectID: project.ID, CWD: tc.cwd, WorktreeDir: tc.worktreeDir,
			})))
			got, err := srv.resolveShellCWD(ctx, tc.sessionID)
			must.NoErr(t, err, "resolveShellCWD")
			if !sameServePath(got, tc.cwd) {
				t.Fatalf("resolveShellCWD() = %q, want %q", got, tc.cwd)
			}
		})
	}
}

func TestResolveShellCWDUsesPersistedNoProjectWorkspace(t *testing.T) {
	srv, store := newServeProjectTestServer(t)
	cwd := t.TempDir()
	now := time.Now().UTC()
	must.NoErr(t, store.Create(context.Background(), &session.Session{
		ID: "shell-no-project", Provider: "mock", Model: "mock", Mode: session.ModeChat,
		Origin: session.OriginWeb, Status: session.StatusActive, CWD: cwd, CreatedAt: now, UpdatedAt: now,
	}))
	got, err := srv.resolveShellCWD(context.Background(), "shell-no-project")
	must.NoErr(t, err)
	if !sameServePath(got, cwd) {
		t.Fatalf("resolveShellCWD() = %q, want %q", got, cwd)
	}
}

func TestServeShellServerStopTerminatesProcess(t *testing.T) {
	srv, _, cwd := newShellTestServer(t, false)
	manager, err := srv.shellEndpoints.Manager(srv.shellSessionExists)
	must.NoErr(t, err)
	shell, _, err := manager.Create("shell-session", cwd, 80, 24)
	must.NoErr(t, err)
	must.NoErr(t, srv.Stop(context.Background()))
	waitForShellExit(t, shell)
}

func TestServeShellMethodsAuthOriginAndPathBinding(t *testing.T) {
	srv, _, cwd := newShellTestServer(t, true)
	ts := httptest.NewServer(srv.httpHandler())
	defer ts.Close()
	base := ts.URL + "/ui/v1/sessions/shell-session/shell"

	unauthorized := shellJSONRequest(t, ts.Client(), http.MethodPost, base, "", map[string]any{"cols": 80, "rows": 24})
	unauthorized.Body.Close()
	if unauthorized.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthorized status=%d", unauthorized.StatusCode)
	}

	request, _ := http.NewRequest(http.MethodPost, base, strings.NewReader(`{"cols":80,"rows":24}`))
	request.Header.Set("Authorization", "Bearer secret")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "https://evil.example")
	request.Header.Set("Sec-Fetch-Site", "cross-site")
	crossOrigin, err := ts.Client().Do(request)
	must.NoErr(t, err)
	crossOrigin.Body.Close()
	if crossOrigin.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin status=%d", crossOrigin.StatusCode)
	}

	arbitrary := shellJSONRequest(t, ts.Client(), http.MethodPost, base, "secret", map[string]any{"cols": 80, "rows": 24, "cwd": t.TempDir()})
	arbitrary.Body.Close()
	if arbitrary.StatusCode != http.StatusBadRequest {
		t.Fatalf("client path status=%d", arbitrary.StatusCode)
	}

	missing := shellJSONRequest(t, ts.Client(), http.MethodPost, strings.Replace(base, "shell-session", "missing", 1), "secret", map[string]any{"cols": 80, "rows": 24})
	missing.Body.Close()
	if missing.StatusCode != http.StatusNotFound {
		t.Fatalf("missing session status=%d", missing.StatusCode)
	}

	method := shellJSONRequest(t, ts.Client(), http.MethodPatch, base, "secret", nil)
	method.Body.Close()
	if method.StatusCode != http.StatusMethodNotAllowed || method.Header.Get("Allow") != "POST, DELETE" {
		t.Fatalf("method status=%d allow=%q", method.StatusCode, method.Header.Get("Allow"))
	}

	created := shellJSONRequest(t, ts.Client(), http.MethodPost, base, "secret", map[string]any{"cols": 80, "rows": 24})
	payload := decodeShellResponse[shellCreateResponse](t, created)
	if payload.CWD != cwd {
		t.Fatalf("shell cwd=%q want authoritative %q", payload.CWD, cwd)
	}
}

func TestServeShellCapabilityAdvertisesSupportedFirstPartyUI(t *testing.T) {
	srv, _, _ := newShellTestServer(t, false)
	recorder := webtest.Serve(srv.handleCapabilities, httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil))
	webtest.Status(t, recorder, http.StatusOK)
	var payload map[string]any
	must.NoErr(t, json.Unmarshal(recorder.Body.Bytes(), &payload))
	shell, _ := payload["shell"].(map[string]any)
	if shell["enabled"] != true || shell["transport"] != "http_sse" {
		t.Fatalf("shell capability = %#v", shell)
	}

	srv.cfg.ui = false
	recorder = webtest.Serve(srv.handleCapabilities, httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil))
	must.NoErr(t, json.Unmarshal(recorder.Body.Bytes(), &payload))
	shell, _ = payload["shell"].(map[string]any)
	if shell["enabled"] != false {
		t.Fatalf("API-only shell capability = %#v", shell)
	}
}

func waitForShellExit(t *testing.T, shell *serveShell) {
	t.Helper()
	waitForServeCondition(t, 3*time.Second, func() bool {
		return !shell.Alive()
	}, "shell process did not exit")
}
