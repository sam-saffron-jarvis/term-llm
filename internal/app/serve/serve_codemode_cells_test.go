package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
	"github.com/term-llm/term-llm/internal/tools"
)

func cellTestRuntime(t *testing.T, id, dir string, allow bool) *serveRuntime {
	t.Helper()
	cfg := tools.DefaultToolConfig()
	cfg.Enabled = []string{"spawn_script", "read_file"}
	cfg.BaseDir = dir
	cfg.Workspace = "none"
	if allow {
		cfg.ReadDirs = []string{dir}
	}
	manager, err := tools.NewToolManager(&cfg, nil)
	must.NoErr(t, err)
	e := engine.NewEngine(mockprovider.NewMockProvider("cells"), nil)
	rt := &serveRuntime{engine: e, toolMgr: manager}
	manager.CodeModePromptBinder = rt.codeModeCellPrompts
	manager.SetupEngine(e)
	t.Cleanup(func() { e.CloseCodeMode(); rt.clearPendingApprovals(); manager.ApprovalMgr.Close() })
	return rt
}
func waitScriptPrompt(t *testing.T, rt *serveRuntime) serveApprovalPrompt {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		p := rt.pendingApprovalPrompts()
		if len(p) > 0 {
			return p[0]
		}
		select {
		case <-deadline:
			t.Fatal("idle approval not published")
		default:
			time.Sleep(200 * time.Microsecond)
		}
	}
}

// A wait may return as soon as the cell produces output, even while it is
// still finishing or responding to Stop. Observe through the terminal receipt.
func waitScriptTerminal(ctx context.Context, rt *serveRuntime, sessionID, cellID string) (core.CodeModeCallResult, error) {
	ctx, cancel := context.WithTimeout(core.ContextWithSessionID(ctx, sessionID), 5*time.Second)
	defer cancel()
	for {
		result, err := rt.engine.WaitCodeMode(ctx, cellID, time.Second, 0)
		if err != nil {
			return result, err
		}
		switch result.Status {
		case "running", "yielded", "cancelling":
			if err := ctx.Err(); err != nil {
				return result, err
			}
		default:
			return result, nil
		}
	}
}

func TestCodeModeIdleApprovalsParkPermitsAndReconnect(t *testing.T) {
	dir := t.TempDir()
	must.NoErr(t, os.WriteFile(filepath.Join(dir, "file"), []byte("content"), 0600))
	const count = 17
	runtimes := make([]*serveRuntime, count)
	ids := make([]string, count)
	for i := range count {
		ids[i] = fmt.Sprintf("approval-%d", i)
		runtimes[i] = cellTestRuntime(t, ids[i], dir, false)
	}
	// More unanswered prompts than the process executing-tool cap must not freeze
	// unrelated read-only work or a later turn's own approval prompts.
	spawnOne := func(i int) error {
		id := ids[i]
		rt := runtimes[i]
		ctx := core.ContextWithSessionID(context.Background(), id)
		r, err := rt.engine.ExecCodeMode(ctx, `text('ready');await tools.read_file({path:'file'});text('approved')`, time.Second, 0)
		if err != nil || r.IsError {
			return fmt.Errorf("spawn %s: %+v %v", id, r, err)
		}
		deadline := time.After(5 * time.Second)
		for {
			p := rt.pendingApprovalPrompts()
			if len(p) > 0 {
				if p[0].CellID != r.CellID {
					return fmt.Errorf("approval lost cell owner %+v", p[0])
				}
				return nil
			}
			select {
			case <-deadline:
				return fmt.Errorf("idle approval not published for %s", id)
			default:
				time.Sleep(200 * time.Microsecond)
			}
		}
	}
	// Warm up QuickJS compilation on cell 0 before launching the rest with bounded concurrency.
	must.NoErr(t, spawnOne(0))
	sem := make(chan struct{}, 4)
	var spawnWG sync.WaitGroup
	errs := make(chan error, count-1)
	for i := 1; i < count; i++ {
		sem <- struct{}{}
		spawnWG.Add(1)
		go func(i int) {
			defer func() { <-sem; spawnWG.Done() }()
			if err := spawnOne(i); err != nil {
				errs <- err
			}
		}(i)
	}
	spawnWG.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	free := cellTestRuntime(t, "free", dir, true)
	r, err := free.engine.ExecCodeMode(core.ContextWithSessionID(t.Context(), "free"), `text(await tools.read_file({path:'file'}))`, 0, 0)
	if err != nil || r.IsError {
		t.Fatalf("spawn unrelated work: %+v %v", r, err)
	}
	r, err = waitScriptTerminal(t.Context(), free, "free", r.CellID)
	if err != nil || r.Status != "completed" {
		t.Fatalf("unanswered approvals exhausted process permits: %+v %v", r, err)
	}
	rt := runtimes[0]
	p := waitScriptPrompt(t, rt)
	var rebound map[string]any
	rt.rebindCellApprovals(p.SessionID, func(event string, data map[string]any) error { rebound = data; return nil })
	if rebound["approval_id"] != p.ApprovalID || rebound["cell_id"] != p.CellID {
		t.Fatalf("rebind changed identity: %+v", rebound)
	}
	nextCtx, cancel := context.WithCancel(context.Background())
	cancel()
	rt.approvalMu.Lock()
	rt.approvalCtx = nextCtx
	rt.approvalMu.Unlock()
	// Cancelling a new turn/transport cannot cancel this earlier cell's prompt.
	if len(rt.pendingApprovalPrompts()) != 1 {
		t.Fatal("new transport cancelled old prompt")
	}
	once := -1
	for _, opt := range p.Options {
		if opt.Choice == "once" {
			once = opt.Index
		}
	}
	if once < 0 {
		t.Fatal("missing once option")
	}
	must.NoErr(t, rt.submitApproval(ids[0], p.ApprovalID, once, false, false))
	result, err := waitScriptTerminal(t.Context(), rt, ids[0], p.CellID)
	if err != nil || result.Status != "completed" {
		t.Fatalf("approved idle cell: %+v %v", result, err)
	}
	var cancelWG sync.WaitGroup
	cancelErrs := make(chan error, len(runtimes)-1)
	for i := 1; i < len(runtimes); i++ {
		cancelWG.Add(1)
		go func(rt *serveRuntime, id string) {
			defer cancelWG.Done()
			p := rt.pendingApprovalPrompts()
			if len(p) == 0 {
				cancelErrs <- fmt.Errorf("missing pending prompt for %s", id)
				return
			}
			rt.engine.InterruptCodeModeSession(id)
			result, err := waitScriptTerminal(t.Context(), rt, id, p[0].CellID)
			if err != nil || result.Status != "cancelled" {
				cancelErrs <- fmt.Errorf("Stop left idle prompt: %+v %v", result, err)
			}
		}(runtimes[i], ids[i])
	}
	cancelWG.Wait()
	close(cancelErrs)
	for err := range cancelErrs {
		t.Fatal(err)
	}
}
func TestCodeModeIdleStopEndpointCancelsAllAndProtectsEviction(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "file"), []byte("content"), 0600)
	rt := cellTestRuntime(t, "idle", dir, false)
	mgr := newServeSessionManager(time.Hour, 5, nil)
	defer mgr.Close()
	putTestSession(mgr, "idle", rt)
	server := &serveServer{sessionMgr: mgr}
	var cells []string
	for range 2 {
		r, err := rt.engine.ExecCodeMode(core.ContextWithSessionID(context.Background(), "idle"), `text('ready');await tools.read_file({path:'file'});store('bad',true)`, time.Second, 0)
		if err != nil || r.IsError {
			t.Fatalf("spawn %+v %v", r, err)
		}
		cells = append(cells, r.CellID)
	}
	waitScriptPrompt(t, rt)
	if !rt.hasActiveActivity() {
		t.Fatal("idle runtime with live cell became evictable")
	}
	for _, body := range []string{fmt.Sprintf(`{"cell_id":%q}`, cells[0]), `{}`} {
		request := webtest.JSON(http.MethodPost, "/v1/sessions/idle/code-cells/cancel", body)
		response := httptest.NewRecorder()
		server.routeSessionCore(response, request, "idle", "idle", "code-cells/cancel")
		webtest.Status(t, response, 200, "idle cancel")
	}
	for _, id := range cells {
		result, err := rt.engine.WaitCodeMode(core.ContextWithSessionID(context.Background(), "idle"), id, time.Second, 0)
		if err != nil || result.Status != "cancelled" || result.StateCommitted {
			t.Fatalf("Stop %+v %v", result, err)
		}
	}
	response := httptest.NewRecorder()
	server.handleCodeCells(response, httptest.NewRequest("GET", "/v1/sessions/idle/code-cells", nil), "idle", "code-cells")
	var state struct {
		Cells []core.CodeModeCellSummary `json:"cells"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &state); err != nil || len(state.Cells) != 2 {
		t.Fatalf("terminal outcomes missing: %s %v", response.Body.String(), err)
	}
}

func TestCodeModeParallelApprovalWaitersDoNotStarveOtherSessions(t *testing.T) {
	dir := t.TempDir()
	must.NoErr(t, os.WriteFile(filepath.Join(dir, "file"), []byte("approved"), 0600))
	const parallelCount = 6
	var wg sync.WaitGroup
	errs := make(chan error, parallelCount)
	for i := range parallelCount {
		id := fmt.Sprintf("parallel-approval-%d", i)
		rt := cellTestRuntime(t, id, dir, false)
		wg.Add(1)
		go func(rt *serveRuntime, id string) {
			defer wg.Done()
			result, err := rt.engine.ExecCodeMode(core.ContextWithSessionID(context.Background(), id), `text('ready');await Promise.all([1,2,3,4].map(()=>tools.read_file({path:'file'})))`, time.Second, 0)
			if err != nil || result.IsError {
				errs <- fmt.Errorf("spawn %s: %+v %v", id, result, err)
				return
			}
			deadline := time.After(5 * time.Second)
			for {
				if len(rt.pendingApprovalPrompts()) > 0 {
					return
				}
				select {
				case <-deadline:
					errs <- fmt.Errorf("idle approval not published for %s", id)
					return
				default:
					time.Sleep(200 * time.Microsecond)
				}
			}
		}(rt, id)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	free := cellTestRuntime(t, "unrelated-approved", dir, true)
	result, err := free.engine.ExecCodeMode(core.ContextWithSessionID(context.Background(), "unrelated-approved"), `text(await tools.read_file({path:'file'}))`, 2*time.Second, 0)
	if err != nil || result.Status != "completed" {
		t.Fatalf("prompt-mutex waiters exhausted shared permits: %+v %v", result, err)
	}
}

func TestCodeModeCellApprovalsAreSessionScoped(t *testing.T) {
	rt := cellTestRuntime(t, "a", t.TempDir(), true)
	a, err := rt.engine.ExecCodeMode(core.ContextWithSessionID(t.Context(), "a"), `for (;;) await sleep(1000)`, 0, 0)
	if err != nil || a.IsError {
		t.Fatalf("spawn A: %+v %v", a, err)
	}
	mgr := newServeSessionManager(time.Hour, 5, nil)
	defer mgr.Close()
	putTestSession(mgr, "a", rt)
	srv := &serveServer{sessionMgr: mgr}
	// Only the foreign approval collides with A's actual ID. The local
	// approval has a different cell ID and belongs in A's endpoint response.
	foreign := newServePendingApproval("foreign", false, false, false, "")
	foreign.SessionID, foreign.CellID = "b", a.CellID
	local := newServePendingApproval("local", false, false, false, "")
	local.SessionID, local.CellID = "a", "s3k9x"
	if local.CellID == a.CellID {
		local.CellID = "s3k9y"
	}
	rt.approvalMu.Lock()
	rt.pendingApprovals = map[string]*servePendingApproval{foreign.ApprovalID: foreign, local.ApprovalID: local}
	rt.approvalMu.Unlock()
	w := httptest.NewRecorder()
	srv.handleCodeCells(w, httptest.NewRequest(http.MethodGet, "/v1/sessions/a/code-cells", nil), "a", "code-cells")
	var response struct {
		Cells     []core.CodeModeCellSummary `json:"cells"`
		Approvals []serveApprovalPrompt      `json:"pending_approvals"`
	}
	must.NoErr(t, json.Unmarshal(w.Body.Bytes(), &response))
	if w.Code != http.StatusOK || len(response.Cells) != 1 || response.Cells[0].Status != "running" || len(response.Approvals) != 1 || response.Approvals[0].ApprovalID != local.ApprovalID {
		t.Fatalf("foreign approval entered session A: %d %s", w.Code, w.Body.String())
	}
	if err := rt.submitApproval("a", foreign.ApprovalID, 0, true, false); err != errServeApprovalNotPending {
		t.Fatalf("foreign submission = %v", err)
	}
	var rebound []any
	rt.rebindCellApprovals("b", func(_ string, data map[string]any) error { rebound = append(rebound, data["approval_id"]); return nil })
	if len(rebound) != 1 || rebound[0] != foreign.ApprovalID {
		t.Fatalf("foreign rebinding: %v", rebound)
	}
}
