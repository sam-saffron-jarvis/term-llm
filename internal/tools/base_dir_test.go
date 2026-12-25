package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func mustToolArgs(t *testing.T, v any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(v)
	must.NoErr(t, err, "Marshal args")
	return data
}

func TestToolsResolveRelativePathsAgainstBaseDir(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	cfg := &ToolConfig{BaseDir: base}
	ctx := context.Background()

	writeOut, err := NewWriteFileTool(nil, cfg).Execute(ctx, mustToolArgs(t, WriteFileArgs{Path: "notes/todo.txt", Content: "alpha\nneedle\n"}))
	must.NoErr(t, err, "write Execute")
	if writeOut.IsError {
		t.Fatalf("write returned tool error: %s", writeOut.Content)
	}
	if got, err := os.ReadFile(filepath.Join(base, "notes", "todo.txt")); err != nil || string(got) != "alpha\nneedle\n" {
		t.Fatalf("written file = %q, %v", string(got), err)
	}

	readOut, err := NewReadFileTool(nil, DefaultOutputLimits(), cfg).Execute(ctx, mustToolArgs(t, ReadFileArgs{Path: "notes/todo.txt"}))
	must.NoErr(t, err, "read Execute")
	if !strings.Contains(readOut.Content, "2: needle") {
		t.Fatalf("read output = %q, want line from BaseDir file", readOut.Content)
	}

	globOut, err := NewGlobTool(nil, cfg).Execute(ctx, mustToolArgs(t, GlobArgs{Pattern: "notes/*.txt"}))
	must.NoErr(t, err, "glob Execute")
	if !strings.Contains(globOut.Content, filepath.Join(base, "notes", "todo.txt")) {
		t.Fatalf("glob output = %q, want BaseDir path", globOut.Content)
	}

	grepOut, err := NewGrepTool(nil, DefaultOutputLimits(), cfg).Execute(ctx, mustToolArgs(t, GrepArgs{Pattern: "needle", Path: "notes"}))
	must.NoErr(t, err, "grep Execute")
	// Grep shows paths relative to BaseDir; they must round-trip into read_file.
	relPath := filepath.Join("notes", "todo.txt")
	canonicalBase, err := filepath.EvalSymlinks(base)
	must.NoErr(t, err)
	if !strings.HasPrefix(grepOut.Content, "[paths relative to: "+canonicalBase+"]\n") ||
		!strings.Contains(grepOut.Content, "\n"+relPath+" (1 match):") ||
		strings.Contains(grepOut.Content, filepath.Join(canonicalBase, relPath)) {
		t.Fatalf("grep output = %q, want BaseDir-relative match", grepOut.Content)
	}
	roundTrip, err := NewReadFileTool(nil, DefaultOutputLimits(), cfg).Execute(ctx, mustToolArgs(t, ReadFileArgs{Path: relPath}))
	if err != nil || !strings.Contains(roundTrip.Content, "2: needle") {
		t.Fatalf("read_file(%q) from grep output = %q, %v", relPath, roundTrip.Content, err)
	}

	shellOut, err := NewShellTool(nil, cfg, DefaultOutputLimits()).Execute(ctx, mustToolArgs(t, ShellArgs{Command: "pwd"}))
	must.NoErr(t, err, "shell Execute")
	if !strings.Contains(shellOut.Content, base) {
		t.Fatalf("shell output = %q, want pwd in BaseDir %q", shellOut.Content, base)
	}
}

func TestUnboundDaemonToolsRejectAmbientCWD(t *testing.T) {
	base := t.TempDir()
	must.NoErr(t, os.WriteFile(filepath.Join(base, "marker.txt"), []byte("bound marker\n"), 0o644))
	cfg := &ToolConfig{RequireExplicitWorkingDir: true}
	ctx := context.Background()
	if errs := (&ToolConfig{RequireExplicitWorkingDir: true, ReadDirs: []string{"relative-read"}, WriteDirs: []string{"relative-write"}}).Validate(); len(errs) != 2 {
		t.Fatalf("relative unbound allowlist validation = %v", errs)
	}
	mgr, err := NewToolManager(&ToolConfig{Enabled: []string{ReadFileToolName}, RequireExplicitWorkingDir: true}, nil)
	must.NoErr(t, err)
	if err := mgr.SetBaseDir("relative-binding"); err == nil || !strings.Contains(err.Error(), "absolute path") {
		t.Fatalf("relative unbound binding = %v", err)
	}
	must.NoErr(t, mgr.SetBaseDir(base), "absolute binding")

	readOut, err := NewReadFileTool(nil, DefaultOutputLimits(), cfg).Execute(ctx, mustToolArgs(t, ReadFileArgs{Path: "marker.txt"}))
	must.NoErr(t, err)
	if !strings.Contains(readOut.Content, "relative path requires") {
		t.Fatalf("unbound relative read = %#v", readOut)
	}
	globOut, err := NewGlobTool(nil, cfg).Execute(ctx, mustToolArgs(t, GlobArgs{Pattern: "*.go"}))
	must.NoErr(t, err)
	if !strings.Contains(globOut.Content, "relative path requires") {
		t.Fatalf("unbound default glob = %#v", globOut)
	}
	shellOut, err := NewShellTool(nil, cfg, DefaultOutputLimits()).Execute(ctx, mustToolArgs(t, ShellArgs{Command: "pwd"}))
	must.NoErr(t, err)
	if !shellOut.IsError || !strings.Contains(shellOut.Content, "working_dir is required") {
		t.Fatalf("unbound default shell = %#v", shellOut)
	}
	shellOut, err = NewShellTool(nil, cfg, DefaultOutputLimits()).Execute(ctx, mustToolArgs(t, ShellArgs{Command: "pwd", WorkingDir: "relative"}))
	must.NoErr(t, err)
	if !shellOut.IsError || !strings.Contains(shellOut.Content, "relative working_dir requires") {
		t.Fatalf("unbound relative shell dir = %#v", shellOut)
	}

	readOut, err = NewReadFileTool(nil, DefaultOutputLimits(), cfg).Execute(ctx, mustToolArgs(t, ReadFileArgs{Path: filepath.Join(base, "marker.txt")}))
	if err != nil || readOut.IsError || !strings.Contains(readOut.Content, "bound marker") {
		t.Fatalf("absolute read = %#v, %v", readOut, err)
	}
	shellOut, err = NewShellTool(nil, cfg, DefaultOutputLimits()).Execute(ctx, mustToolArgs(t, ShellArgs{Command: "pwd", WorkingDir: base}))
	if err != nil || shellOut.IsError || !strings.Contains(shellOut.Content, base) {
		t.Fatalf("absolute shell dir = %#v, %v", shellOut, err)
	}

	cfg.UpdateBaseDir(base)
	readOut, err = NewReadFileTool(nil, DefaultOutputLimits(), cfg).Execute(ctx, mustToolArgs(t, ReadFileArgs{Path: "marker.txt"}))
	if err != nil || readOut.IsError || !strings.Contains(readOut.Content, "bound marker") {
		t.Fatalf("bound relative read = %#v, %v", readOut, err)
	}
	shellOut, err = NewShellTool(nil, cfg, DefaultOutputLimits()).Execute(ctx, mustToolArgs(t, ShellArgs{Command: "pwd"}))
	if err != nil || shellOut.IsError || !strings.Contains(shellOut.Content, base) {
		t.Fatalf("bound default shell = %#v, %v", shellOut, err)
	}
}

func TestToolManagerSetBaseDirUpdatesRegisteredTools(t *testing.T) {
	t.Parallel()

	first := t.TempDir()
	second := t.TempDir()
	cfg := &ToolConfig{Enabled: []string{ReadFileToolName}, BaseDir: first}
	mgr, err := NewToolManager(cfg, nil)
	must.NoErr(t, err, "NewToolManager")
	must.NoErr(t, os.WriteFile(filepath.Join(second, "marker.txt"), []byte("from second\n"), 0o644), "WriteFile marker")
	must.NoErr(t, mgr.SetBaseDir(second), "SetBaseDir")
	mgr.ApprovalMgr.WorkspacePromptFunc = func(workspace string) (WorkspaceApprovalResult, error) {
		if workspace != second {
			t.Fatalf("workspace = %q, want %q", workspace, second)
		}
		return WorkspaceApprovalResult{Approved: true}, nil
	}
	tool, ok := mgr.Registry.tools[ReadFileToolName].(*ReadFileTool)
	if !ok {
		t.Fatalf("read_file tool missing from registry")
	}
	out, err := tool.Execute(context.Background(), mustToolArgs(t, ReadFileArgs{Path: "marker.txt"}))
	must.NoErr(t, err, "read Execute")
	if !strings.Contains(out.Content, "from second") {
		t.Fatalf("read output = %q, want file from updated BaseDir", out.Content)
	}
}
