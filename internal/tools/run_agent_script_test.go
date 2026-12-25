package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestRunAgentScriptTool(t *testing.T) {
	// Create a temp agent directory with test scripts
	agentDir := t.TempDir()

	// Create a simple script that echoes its args
	echoScript := filepath.Join(agentDir, "echo.sh")
	os.WriteFile(echoScript, []byte("#!/bin/sh\necho \"hello $@\"\n"), 0755)

	limits := DefaultOutputLimits()
	runAgentScriptCommand = func(_ context.Context, _ string, argv []string, _ string, stdout, _ *limitedBuffer) error {
		_, _ = stdout.Write([]byte("hello " + strings.Join(argv, " ") + "\n"))
		return nil
	}
	t.Cleanup(func() { runAgentScriptCommand = executeAgentScriptCommand })

	tests := []struct {
		name     string
		agentDir string
		args     RunAgentScriptArgs
		wantErr  string // substring expected in output (empty = no error)
		wantOut  string // substring expected in output
		wantExit string // exit code substring
	}{
		{
			name:     "missing script param",
			agentDir: agentDir,
			args:     RunAgentScriptArgs{},
			wantErr:  "script is required",
		},
		{
			name:     "empty agent dir",
			agentDir: "",
			args:     RunAgentScriptArgs{Script: "echo.sh"},
			wantErr:  "no agent directory configured",
		},
		{
			name:     "path traversal with dots",
			agentDir: agentDir,
			args:     RunAgentScriptArgs{Script: "../foo.sh"},
			wantErr:  "must not contain path separators",
		},
		{
			name:     "path traversal with slash",
			agentDir: agentDir,
			args:     RunAgentScriptArgs{Script: "subdir/evil.sh"},
			wantErr:  "must not contain path separators",
		},
		{
			name:     "path traversal with backslash",
			agentDir: agentDir,
			args:     RunAgentScriptArgs{Script: "subdir\\evil.sh"},
			wantErr:  "must not contain path separators",
		},
		{
			name:     "script not found",
			agentDir: agentDir,
			args:     RunAgentScriptArgs{Script: "nonexistent.sh"},
			wantErr:  "script not found",
		},
		{
			name:     "successful execution",
			agentDir: agentDir,
			args:     RunAgentScriptArgs{Script: "echo.sh"},
			wantOut:  "hello",
			wantExit: "exit_code: 0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &ToolConfig{AgentDir: tt.agentDir}
			tool := NewRunAgentScriptTool(cfg, limits)

			argsJSON, _ := json.Marshal(tt.args)
			output, err := tool.Execute(context.Background(), argsJSON)
			must.NoErr(t, err, "Execute returned error")

			text := output.Content
			wantIsError := tt.wantErr != ""
			if output.IsError != wantIsError {
				t.Errorf("IsError = %v, want %v; output: %s", output.IsError, wantIsError, text)
			}
			if tt.wantErr != "" {
				if !strings.Contains(text, tt.wantErr) {
					t.Errorf("expected error containing %q, got: %s", tt.wantErr, text)
				}
				return
			}
			if tt.wantOut != "" && !strings.Contains(text, tt.wantOut) {
				t.Errorf("expected output containing %q, got: %s", tt.wantOut, text)
			}
			if tt.wantExit != "" && !strings.Contains(text, tt.wantExit) {
				t.Errorf("expected %q in output, got: %s", tt.wantExit, text)
			}
		})
	}
}

func TestRunAgentScriptTool_ExecutionFailureStatus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("script execution status test requires POSIX executable files")
	}
	tests := []struct {
		name        string
		mode        os.FileMode
		content     string
		wantContent string
	}{
		{
			name:        "unexecutable script",
			mode:        0644,
			content:     "#!/bin/sh\necho diagnostic >&2\n",
			wantContent: "script error",
		},
		{
			name:        "nonzero exit",
			mode:        0755,
			content:     "#!/bin/sh\necho diagnostic >&2\nexit 7\n",
			wantContent: "exit_code: 7",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agentDir := t.TempDir()
			must.NoErr(t, os.WriteFile(filepath.Join(agentDir, "test.sh"), []byte(tt.content), tt.mode), "write script")
			tool := NewRunAgentScriptTool(&ToolConfig{AgentDir: agentDir}, DefaultOutputLimits())
			args, err := json.Marshal(RunAgentScriptArgs{Script: "test.sh"})
			must.NoErr(t, err, "marshal args")

			output, err := tool.Execute(context.Background(), args)
			must.NoErr(t, err, "Execute returned error")
			if !output.IsError {
				t.Errorf("expected IsError=true, got output: %s", output.Content)
			}
			if !strings.Contains(output.Content, tt.wantContent) {
				t.Errorf("expected output containing %q, got: %s", tt.wantContent, output.Content)
			}
		})
	}
}

func TestRunAgentScriptTool_ContextFailureStatus(t *testing.T) {
	agentDir := t.TempDir()
	must.NoErr(t, os.WriteFile(filepath.Join(agentDir, "wait.sh"), []byte("#!/bin/sh\n"), 0755), "write script")
	oldCommand := runAgentScriptCommand
	runAgentScriptCommand = func(ctx context.Context, _ string, _ []string, _ string, _, _ *limitedBuffer) error {
		<-ctx.Done()
		return ctx.Err()
	}
	t.Cleanup(func() { runAgentScriptCommand = oldCommand })
	tool := NewRunAgentScriptTool(&ToolConfig{AgentDir: agentDir}, DefaultOutputLimits())
	args, err := json.Marshal(RunAgentScriptArgs{Script: "wait.sh"})
	must.NoErr(t, err, "marshal args")
	tests := []struct {
		name         string
		context      func() (context.Context, context.CancelFunc)
		wantTimedOut bool
		wantMarker   string
	}{
		{
			name: "deadline",
			context: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			},
			wantTimedOut: true,
			wantMarker:   "[Command timed out]",
		},
		{
			name: "cancellation",
			context: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, func() {}
			},
			wantMarker: "[Command canceled]",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := tt.context()
			defer cancel()
			output, err := tool.Execute(ctx, args)
			must.NoErr(t, err, "Execute returned error")
			if !output.IsError || output.TimedOut != tt.wantTimedOut {
				t.Fatalf("context-failed script flags = IsError:%v TimedOut:%v; want true, %v", output.IsError, output.TimedOut, tt.wantTimedOut)
			}
			if !strings.Contains(output.Content, tt.wantMarker) {
				t.Fatalf("context-failed script output = %q, want marker %q", output.Content, tt.wantMarker)
			}
		})
	}
}

func TestRunAgentScriptTool_SymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test not supported on Windows")
	}

	// Create agent dir and an external dir
	agentDir := t.TempDir()
	externalDir := t.TempDir()

	// Create an external script
	externalScript := filepath.Join(externalDir, "evil.sh")
	os.WriteFile(externalScript, []byte("#!/bin/sh\necho pwned\n"), 0755)

	// Create a symlink inside agent dir pointing outside
	symlink := filepath.Join(agentDir, "evil.sh")
	os.Symlink(externalScript, symlink)

	cfg := &ToolConfig{AgentDir: agentDir}
	tool := NewRunAgentScriptTool(cfg, DefaultOutputLimits())

	args, _ := json.Marshal(RunAgentScriptArgs{Script: "evil.sh"})
	output, err := tool.Execute(context.Background(), args)
	must.NoErr(t, err, "Execute returned error")

	text := output.Content
	if !strings.Contains(text, "SYMLINK_ESCAPE") {
		t.Errorf("expected SYMLINK_ESCAPE error, got: %s", text)
	}
}

func TestRunAgentScriptTool_DirectoryTarget(t *testing.T) {
	agentDir := t.TempDir()

	// Create a subdirectory with the same name as a "script"
	os.Mkdir(filepath.Join(agentDir, "notascript.sh"), 0755)

	cfg := &ToolConfig{AgentDir: agentDir}
	tool := NewRunAgentScriptTool(cfg, DefaultOutputLimits())

	args, _ := json.Marshal(RunAgentScriptArgs{Script: "notascript.sh"})
	output, err := tool.Execute(context.Background(), args)
	must.NoErr(t, err, "Execute returned error")

	text := output.Content
	if !strings.Contains(text, "directory, not a file") {
		t.Errorf("expected directory error, got: %s", text)
	}
}

func TestRunAgentScriptTool_ArgsAreNotShellExpanded(t *testing.T) {
	runAgentScriptCommand = func(_ context.Context, _ string, argv []string, _ string, stdout, _ *limitedBuffer) error {
		if len(argv) > 0 {
			_, _ = stdout.Write([]byte(argv[0] + "\n"))
		}
		return nil
	}
	t.Cleanup(func() { runAgentScriptCommand = executeAgentScriptCommand })

	agentDir := t.TempDir()
	must.NoErr(t, os.WriteFile(filepath.Join(agentDir, "echo.sh"), []byte("#!/bin/sh\nprintf '%s\\n' \"$1\"\n"), 0755), "write script")

	cfg := &ToolConfig{AgentDir: agentDir}
	tool := NewRunAgentScriptTool(cfg, DefaultOutputLimits())

	args, _ := json.Marshal(RunAgentScriptArgs{
		Script: "echo.sh",
		Args:   "hello; echo injected",
	})
	output, err := tool.Execute(context.Background(), args)
	must.NoErr(t, err, "Execute returned error")

	text := output.Content
	if !strings.Contains(text, "hello;") {
		t.Fatalf("expected literal shell metacharacters in output, got: %s", text)
	}
	if strings.Contains(text, "injected") {
		t.Fatalf("unexpected shell expansion in output: %s", text)
	}
}

func TestRunAgentScriptTool_ScriptPathWithSpaces(t *testing.T) {
	parent := t.TempDir()
	agentDir := filepath.Join(parent, "agent dir")
	must.NoErr(t, os.MkdirAll(agentDir, 0755), "mkdir agent dir")
	scriptPath := filepath.Join(agentDir, "echo.sh")
	must.NoErr(t, os.WriteFile(scriptPath, []byte("#!/bin/sh\necho spaced\n"), 0755), "write script")
	var executedPath string
	runAgentScriptCommand = func(_ context.Context, script string, _ []string, _ string, stdout, _ *limitedBuffer) error {
		executedPath = script
		_, _ = stdout.Write([]byte("spaced\n"))
		return nil
	}
	t.Cleanup(func() { runAgentScriptCommand = executeAgentScriptCommand })

	cfg := &ToolConfig{AgentDir: agentDir}
	tool := NewRunAgentScriptTool(cfg, DefaultOutputLimits())
	args, _ := json.Marshal(RunAgentScriptArgs{Script: "echo.sh"})

	output, err := tool.Execute(context.Background(), args)
	must.NoErr(t, err, "Execute returned error")
	if executedPath != scriptPath {
		t.Fatalf("executed script path = %q, want %q", executedPath, scriptPath)
	}
	if !strings.Contains(output.Content, "spaced") {
		t.Fatalf("expected script in spaced path to run, got: %s", output.Content)
	}
}

func TestRunAgentScriptTool_TimeoutKillsGrandchildren(t *testing.T) {
	t.Parallel()

	agentDir := t.TempDir()
	must.NoErr(t, os.WriteFile(filepath.Join(agentDir, "hang.sh"), []byte("#!/bin/sh\nsleep 60 & wait\n"), 0755), "write script")

	cfg := &ToolConfig{AgentDir: agentDir}
	tool := NewRunAgentScriptTool(cfg, DefaultOutputLimits())
	args, _ := json.Marshal(RunAgentScriptArgs{
		Script:         "hang.sh",
		TimeoutSeconds: 5,
	})

	// Short parent deadline instead of the 1s timeout_seconds floor; same
	// timeout/kill path, much faster.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	output, err := tool.Execute(ctx, args)
	must.NoErr(t, err, "Execute returned error")
	if !output.TimedOut {
		t.Fatalf("expected timeout for grandchild-holding script, got: %s", output.Content)
	}
}

func TestRunAgentScriptTool_Preview(t *testing.T) {
	cfg := &ToolConfig{AgentDir: "/tmp/agent"}
	tool := NewRunAgentScriptTool(cfg, DefaultOutputLimits())

	tests := []struct {
		name string
		args RunAgentScriptArgs
		want string
	}{
		{
			name: "script only",
			args: RunAgentScriptArgs{Script: "create.sh"},
			want: "create.sh",
		},
		{
			name: "script with args",
			args: RunAgentScriptArgs{Script: "create.sh", Args: "foo bar"},
			want: "create.sh foo bar",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			argsJSON, _ := json.Marshal(tt.args)
			got := tool.Preview(argsJSON)
			if got != tt.want {
				t.Errorf("Preview() = %q, want %q", got, tt.want)
			}
		})
	}
}
