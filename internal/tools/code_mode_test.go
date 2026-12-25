package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/responses"
	"github.com/term-llm/term-llm/internal/skills"
	"github.com/term-llm/term-llm/internal/testutil"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestCodeModeHello(t *testing.T) {
	manager, err := NewToolManager(&ToolConfig{Enabled: []string{CodeModeToolName}, Workspace: "none"}, nil)
	must.NoErr(t, err)
	defer manager.ApprovalMgr.Close()
	h := testutil.NewEngineHarness()
	manager.Registry.RegisterWithEngine(h.Engine)
	h.Provider.AddToolCall("hello-cell", CodeModeToolName, map[string]any{"code": `text("hello");`}).AddTextResponse("done")
	const prompt = "Regression test: use the JavaScript script execution tool (spawn_script or code_mode, whichever is available) to execute exactly:\ntext(\"hello\");\nDo not merely print the code, and do not use the shell or modify files. Wait for completion if necessary and report the result."
	_, err = h.Run(context.Background(), core.Request{Messages: []core.Message{core.UserText(prompt)}, Tools: manager.GetSpecs(), MaxTurns: 3})
	must.NoErr(t, err)
	requests := h.Provider.RecordedRequests()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(requests))
	}
	for _, m := range requests[1].Messages {
		for _, p := range m.Parts {
			if r := p.ToolResult; r != nil && r.ID == "hello-cell" {
				if r.IsError || !strings.Contains(r.Content, `"status":"completed"`) || !strings.Contains(r.Content, `"hello"`) {
					t.Fatalf("script failed: %+v", r)
				}
				t.Logf("code_mode executed text(\"hello\");: %s", r.Content)
				return
			}
		}
	}
	t.Fatal("missing script tool result")
}

func TestCodeModeRequiresEngine(t *testing.T) {
	tool, _ := ToolSpec(CodeModeToolName)
	if tool.Name != CodeModeToolName {
		t.Fatal(tool)
	}
	manager, err := NewToolManager(&ToolConfig{Enabled: []string{CodeModeToolName}}, nil)
	must.NoErr(t, err)
	defer manager.ApprovalMgr.Close()
	executable, _ := manager.Registry.Get(CodeModeToolName)
	if _, err = executable.Execute(context.Background(), json.RawMessage(`{"code":"return 1"}`)); err == nil {
		t.Fatal("unadmitted code mode ran")
	}
	for _, name := range StandardToolNames() {
		if name == CodeModeToolName {
			t.Fatal("global default widened")
		}
	}
}
func TestCodeModeNativeReadWriteShellAndExplicitState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "note.txt")
	must.NoErr(t, os.WriteFile(path, []byte("before"), 0600))
	manager, err := NewToolManager(&ToolConfig{Enabled: []string{CodeModeToolName, ReadFileToolName, WriteFileToolName, ShellToolName}, ReadDirs: []string{dir}, WriteDirs: []string{dir}, BaseDir: dir, Workspace: "none", ShellAllow: []string{"printf *"}, ShellAutoRun: true}, nil)
	must.NoErr(t, err)
	defer manager.ApprovalMgr.Close()
	recorder := &fakeFileRecorder{}
	manager.Registry.SetFileChangeRecorder(recorder)
	h := testutil.NewEngineHarness()
	manager.Registry.RegisterWithEngine(h.Engine)
	// Native results are honestly text envelopes, not guessed business objects.
	code := `const r=await tools.read_file({path:'note.txt'});text(r.text.includes('before'));await tools.write_file({path:'note.txt',content:'after'});const s=await tools.shell({command:'printf hello'});text(s.text.includes('hello'));store('n',7);`
	h.Provider.AddToolCall("cell-one", CodeModeToolName, map[string]any{"code": code}).AddToolCall("cell-two", CodeModeToolName, map[string]any{"code": `text(load('n'));store('n',8)`, "state": map[string]any{"n": 7}}).AddTextResponse("done")
	_, err = h.Run(context.Background(), core.Request{SessionID: "code-session", Messages: []core.Message{core.UserText("Use the owned fixture file and printf")}, Tools: manager.GetSpecs(), MaxTurns: 5})
	must.NoErr(t, err)
	b, _ := os.ReadFile(path)
	if string(b) != "after" {
		t.Fatalf("file %q", b)
	}
	requests := h.Provider.RecordedRequests()
	if len(requests) != 3 {
		t.Fatal(len(requests))
	}
	results := make(map[string]*core.ToolResult)
	for _, m := range requests[2].Messages {
		for _, p := range m.Parts {
			if r := p.ToolResult; r != nil {
				if results[r.ID] != nil {
					t.Fatalf("duplicate tool result %s: %s", r.ID, r.Content)
				}
				results[r.ID] = r
			}
		}
	}
	for _, want := range []struct {
		id string
		n  int
	}{{"cell-one", 7}, {"cell-two", 8}} {
		r := results[want.id]
		if r == nil {
			t.Fatalf("missing tool result %s", want.id)
		}
		var envelope struct {
			Status         string         `json:"status"`
			StateCommitted bool           `json:"state_committed"`
			State          map[string]int `json:"state"`
		}
		if err := json.Unmarshal([]byte(r.Content), &envelope); err != nil {
			t.Fatalf("decode tool result %s: %v; content: %q", r.ID, err, r.Content)
		}
		if r.IsError || envelope.Status != "completed" || !envelope.StateCommitted || len(envelope.State) != 1 || envelope.State["n"] != want.n {
			t.Fatalf("tool result %s: want completed with committed state n=%d, got %s (isError=%t)", r.ID, want.n, r.Content, r.IsError)
		}
	}
	if len(results) != 2 {
		t.Fatalf("got %d tool results, want 2", len(results))
	}
	if len(recorder.records) != 1 || recorder.records[0].ToolCallID == "cell-one" || recorder.records[0].ToolCallID == "" {
		t.Fatalf("child file attribution lost: %+v", recorder.records)
	}
	starts, ends := 0, 0
	for _, ev := range h.Events {
		if ev.ParentToolCallID == "cell-one" {
			if ev.Type == core.EventToolExecStart {
				starts++
			}
			if ev.Type == core.EventToolExecEnd {
				ends++
				if ev.ToolOutput != "" {
					t.Fatal("intermediate body leaked")
				}
			}
		}
	}
	if starts != 3 || ends != 3 {
		t.Fatalf("child events %d/%d", starts, ends)
	}
}
func TestCodeModeGuardianDenialDoesNotCreateTrustedUserTurn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret")
	must.NoErr(t, os.WriteFile(path, []byte("SECRET"), 0600))
	manager, err := NewToolManager(&ToolConfig{Enabled: []string{CodeModeToolName, ReadFileToolName}, Workspace: "none"}, nil)
	must.NoErr(t, err)
	defer manager.ApprovalMgr.Close()
	manager.ApprovalMgr.SetApprovalMode(ModeAuto)
	manager.ApprovalMgr.SetAutoHeadless(true)
	var reviewRequest PolicyReviewRequest
	manager.ApprovalMgr.SetPolicyReviewFunc(func(_ context.Context, r PolicyReviewRequest) (PolicyDecision, error) {
		reviewRequest = r
		return PolicyDecision{Allowed: false, Rationale: "fixture denied", Model: "guardian-fixture"}, nil
	}, nil)
	h := testutil.NewEngineHarness()
	manager.Registry.RegisterWithEngine(h.Engine)
	h.Provider.AddToolCall("denied-cell", CodeModeToolName, map[string]any{"code": `text((await tools.read_file({path:` + quoteJSON(path) + `})).isError);`}).AddTextResponse("done")
	must.NoErr(t, must.ErrOf(h.Run(context.Background(), core.Request{Messages: []core.Message{core.UserText("Only review the fixture; do not invent authorization")}, Tools: manager.GetSpecs(), MaxTurns: 3})))
	if reviewRequest.Path != path {
		t.Fatalf("Guardian not used: %+v", reviewRequest)
	}
	request := h.Provider.RecordedRequests()[1]
	for _, m := range request.Messages {
		for _, p := range m.Parts {
			if p.ToolResult != nil {
				if strings.Contains(p.ToolResult.Content, "SECRET") {
					t.Fatal("denied data leaked")
				}
				if strings.Contains(p.ToolResult.Content, "guardian-fixture") {
					t.Fatal("private Guardian review leaked into provider content")
				}
				audit, _ := json.Marshal(p.ToolResult.ChildCalls)
				if !strings.Contains(string(audit), "guardian-fixture") {
					t.Fatalf("private child Guardian audit lost: %s", audit)
				}
			}
		}
	}
}
func quoteJSON(s string) string { b, _ := json.Marshal(s); return string(b) }
func TestCodeModeModuleAdmissionOriginAndDependencies(t *testing.T) {
	dir := t.TempDir()
	must.NoErr(t, os.WriteFile(filepath.Join(dir, "index.mjs"), []byte(`export const x=1`), 0600))
	activation := &skills.Activation{BaseDir: dir, Skill: &skills.Skill{Name: "probe", Source: skills.SourceLocal, CodeMode: &skills.CodeModeManifest{Module: "index.mjs", Files: []string{"index.mjs"}, Requires: skills.CodeModeRequires{Tools: []string{ReadFileToolName}}}}}
	cfg := &config.Config{}
	manager, err := NewToolManager(&ToolConfig{Enabled: []string{CodeModeToolName, ReadFileToolName}}, cfg)
	must.NoErr(t, err)
	defer manager.ApprovalMgr.Close()
	h := testutil.NewEngineHarness()
	manager.Registry.RegisterWithEngine(h.Engine)
	if err = AdmitSkillCodeModule(h.Engine, manager, activation); err == nil {
		t.Fatal("project module admitted by default")
	}
	manager.ApprovalMgr.SetApprovalMode(ModeYolo)
	must.NoErr(t, AdmitSkillCodeModule(h.Engine, manager, activation))
	manager.ApprovalMgr.SetApprovalMode(ModePrompt)
	h.Provider.AddToolCall("revoked", CodeModeToolName, map[string]any{"code": `await import('skill:probe')`}).AddTextResponse("done")
	must.NoErr(t, must.ErrOf(h.Run(context.Background(), core.Request{Messages: []core.Message{core.UserText("probe")}, Tools: manager.GetSpecs(), MaxTurns: 3})))
	for _, m := range h.Provider.RecordedRequests()[1].Messages {
		for _, p := range m.Parts {
			if p.ToolResult != nil && !strings.Contains(p.ToolResult.Content, "revoked") {
				t.Fatalf("revoked yolo imported: %s", p.ToolResult.Content)
			}
		}
	}
	activation.Skill.UserInstalled = true
	must.NoErr(t, AdmitSkillCodeModule(h.Engine, manager, activation))
	h.Engine.SetAllowedToolsFilter([]string{CodeModeToolName})
	if err = AdmitSkillCodeModule(h.Engine, manager, activation); err == nil {
		t.Fatal("requires granted denied tool")
	}
}
func TestCodeModeBuiltinAgentsResolveAlongsideDirectTools(t *testing.T) {
	r, err := agents.NewRegistry(agents.RegistryConfig{UseBuiltin: true})
	must.NoErr(t, err)
	for _, name := range []string{"developer", "sysadmin"} {
		a, err := r.Get(name)
		must.NoErr(t, err)
		enabled := map[string]bool{}
		for _, n := range a.Tools.Enabled {
			enabled[n] = true
		}
		for _, n := range []string{CodeExecToolName, ReadFileToolName, ShellToolName} {
			if !enabled[n] {
				t.Errorf("%s missing %s", name, n)
			}
		}
	}
	for _, name := range []string{"codebase", "web-researcher", "reviewer"} {
		a, err := r.Get(name)
		must.NoErr(t, err)
		for _, n := range a.Tools.Enabled {
			if IsCodeModeTool(n) {
				t.Errorf("%s default changed", name)
			}
		}
	}
}

func TestCodeModeStateSchemaAcceptsCallerKeysOnResponsesWire(t *testing.T) {
	spec, _ := ToolSpec(CodeModeToolName)
	wire := responses.BuildResponsesTools([]core.ToolSpec{spec})
	raw, err := json.Marshal(wire)
	must.NoErr(t, err)
	var schema []struct {
		Parameters struct {
			Properties map[string]map[string]any `json:"properties"`
		} `json:"parameters"`
	}
	must.NoErr(t, json.Unmarshal(raw, &schema))
	if schema[0].Parameters.Properties["state"]["additionalProperties"] != true {
		t.Fatalf("caller state keys disallowed by provider schema: %s", raw)
	}
}
