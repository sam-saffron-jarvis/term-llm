//go:build linux || darwin

package cmd

import (
	"bytes"
	"database/sql"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/testutil/mcptest"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// Run the real Cobra capture and application in a separate terminal process.
// No replacement resolver or runtime hook can hide a capture/precedence bug.
func TestChatApprovalHandoverProcess(t *testing.T) {
	state := os.Getenv("TERM_LLM_TEST_APPROVAL_HANDOVER")
	if state == "" {
		return
	}
	// TestMain's procenv isolation installs its own data/cache directories.
	// Point this child back at the parent's private, observable fixture.
	t.Setenv("XDG_DATA_HOME", filepath.Join(state, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(state, "cache"))
	args := os.Args
	for len(args) > 0 && args[0] != "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		t.Fatal("missing chat flags")
	}
	must.NoErr(t, chatCmd.ParseFlags(args[1:]))
	must.NoErr(t, runChat(chatCmd, nil))
}

func TestChatApprovalActualHandover(t *testing.T) {
	for _, tt := range []struct {
		name, explicit, initial, selected string
		toggles                           int
	}{
		{"explicit yolo to prompt", "yolo", "yolo", "prompt", 1},
		{"explicit prompt to yolo", "prompt", "prompt", "yolo", 2},
		{"no explicit flag", "", "auto", "yolo", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			state := t.TempDir()
			for _, sub := range []string{"home", "config/term-llm", "data", "cache", "tmp", "workspace", "agents/source", "agents/target"} {
				must.NoErr(t, os.MkdirAll(filepath.Join(state, sub), 0700))
			}
			cfg := fmt.Sprintf(`default_provider: debug
providers:
  debug:
    # Avoid streaming the full handover reply at the interactive demo rate.
    model: fast
    fast_model: fast
sessions:
  enabled: true
skills:
  enabled: false
lifecycle:
  enabled: false
chat:
  approval_mode: auto
  terminal_title: off
agents:
  use_builtin: false
  search_paths: [%q]
`, filepath.Join(state, "agents"))
			must.NoErr(t, os.WriteFile(filepath.Join(state, "config/term-llm/config.yaml"), []byte(cfg), 0600))
			for _, name := range []string{"source", "target"} {
				definition := "name: " + name + "\ndescription: isolated approval probe\nhandover_mode: light\ntools:\n  enabled: []\n"
				must.NoErr(t, os.WriteFile(filepath.Join(state, "agents", name, "agent.yaml"), []byte(definition), 0600))
				must.NoErr(t, os.WriteFile(filepath.Join(state, "agents", name, "system.md"), []byte("Use the debug provider."), 0600))
			}
			executable, err := os.Executable()
			must.NoErr(t, err)
			connections := &mcp.Config{Servers: map[string]mcp.ServerConfig{"source-only": {Command: executable, Env: map[string]string{mcptest.ChildEnv: "1"}}}}
			must.NoErr(t, connections.SaveToPath(filepath.Join(state, "config/term-llm/mcp.json")))
			args := []string{"-test.run=^TestChatApprovalHandoverProcess$", "--", "--text", "--no-search", "--debug", "--agent=source", "--mcp=source-only"}
			if tt.explicit != "" {
				args = append(args, "--approval="+tt.explicit)
			}
			command := exec.Command(executable, args...)
			command.Dir = filepath.Join(state, "workspace")
			command.Env = append(os.Environ(), "TERM_LLM_TEST_APPROVAL_HANDOVER="+state, "CI=", "TERM=xterm-256color", "NO_COLOR=1",
				"HOME="+filepath.Join(state, "home"), "XDG_CONFIG_HOME="+filepath.Join(state, "config"),
				"XDG_DATA_HOME="+filepath.Join(state, "data"), "XDG_CACHE_HOME="+filepath.Join(state, "cache"), "TMPDIR="+filepath.Join(state, "tmp"))
			terminal, err := pty.StartWithSize(command, &pty.Winsize{Rows: 36, Cols: 150})
			must.NoErr(t, err)
			defer terminal.Close()
			var mu sync.Mutex
			var output bytes.Buffer
			readDone := make(chan struct{})
			go func() {
				defer close(readDone)
				buf := make([]byte, 65536)
				for {
					n, err := terminal.Read(buf)
					mu.Lock()
					output.Write(buf[:n])
					mu.Unlock()
					if bytes.Contains(buf[:n], []byte("\x1b[6n")) {
						_, _ = io.WriteString(terminal, "\x1b[1;1R")
					}
					if err != nil {
						return
					}
				}
			}()
			text := func() string { mu.Lock(); defer mu.Unlock(); return output.String() }
			exited := make(chan error, 1)
			go func() { exited <- command.Wait() }()
			finished := false
			defer func() {
				if !finished {
					_ = command.Process.Kill()
					<-exited
				}
				_ = terminal.Close()
				<-readDone
				if t.Failed() {
					t.Logf("PTY transcript:\n%s", text())
				}
			}()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			deadline := time.NewTimer(30 * time.Second)
			defer deadline.Stop()
			wait := func(label string, ready func() bool) {
				t.Helper()
				for !ready() {
					select {
					case <-ticker.C:
					case err := <-exited:
						finished = true
						t.Fatalf("exited before %s: %v", label, err)
					case <-deadline.C:
						t.Fatalf("timeout waiting for %s", label)
					}
				}
			}
			send := func(s string) {
				t.Helper()
				must.NoErr(t, must.ErrOf(io.WriteString(terminal, s)))
			}
			typeIdleCommand := func(name, description string) {
				t.Helper()
				mark := len(text())
				// Durable turn counters can advance before the TUI processes StreamDone.
				// These command completions only appear in the idle composer. Refresh
				// the completion without pressing Enter, which could submit steering.
				probe := name
				wait("idle composer for "+name, func() bool {
					if strings.Contains(text()[mark:], description) {
						return true
					}
					send(probe)
					probe = "\x7f" + name[len(name)-1:] // retype the last character
					return false
				})
			}
			// Query durable session state for the approval and MCP assertions.
			dbPath := filepath.Join(state, "data/term-llm/sessions.db")
			var db *sql.DB
			defer func() {
				if db != nil {
					_ = db.Close()
				}
			}()
			var lastQuery string
			defer func() {
				if t.Failed() {
					t.Logf("last session query: %s", lastQuery)
				}
			}()
			policy := func(agent string, completed bool) string {
				// Configured search-path agents persist filesystem references, never
				// bare lookup names that could acquire user-global trust on resume.
				agent = filepath.Join(state, "agents", agent)
				if db == nil {
					if _, err := os.Stat(dbPath); err != nil {
						return ""
					}
					db, err = sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
					must.NoErr(t, err)
				}
				var mode, selection string
				var users, llms int
				if err := db.QueryRow("SELECT approval_mode, user_turns, llm_turns, COALESCE(mcp, '') FROM sessions WHERE agent = ?", agent).Scan(&mode, &users, &llms, &selection); err != nil {
					lastQuery = err.Error()
					return ""
				}
				lastQuery = fmt.Sprintf("%s %s %d %d", agent, mode, users, llms)
				if completed && (users < 1 || llms < 1) {
					return ""
				}
				if completed {
					wantMCP := ""
					if filepath.Base(agent) == "source" {
						wantMCP = "source-only"
					}
					if selection != wantMCP {
						t.Fatalf("session %s MCP selection=%q want=%q; initial --mcp leaked across relaunch", agent, selection, wantMCP)
					}
				}
				return mode
			}
			wait("initial input", func() bool { return strings.Contains(text(), "\x1b[?2004h") })
			send("markdown*30,markdown*10\r")
			wait("source first turn", func() bool { return policy("source", true) == tt.initial })
			for i := 0; i < tt.toggles; i++ {
				before := policy("source", false)
				send("\x1b[Z")
				wait("persisted toggle", func() bool { return policy("source", false) != before })
			}
			if got := policy("source", false); got != tt.selected {
				t.Fatalf("source selected=%q want=%q", got, tt.selected)
			}
			typeIdleCommand("/handover", "Hand conversation to another agent")
			mark := len(text())
			send(" @target debug:fast\r")
			wait("handover preview", func() bool { return strings.Contains(text()[mark:], "Confirm handover") })
			send("\r")
			wait("target first turn", func() bool { return policy("target", true) != "" })
			if got := policy("target", true); got != tt.selected {
				t.Errorf("persisted target approval=%q want=%q", got, tt.selected)
			}
			typeIdleCommand("/quit", "Exit chat")
			// Report uses the target's constructed ApprovalManager, not just the
			// requested mode or source session metadata.
			wantEffective := "approval: requested=" + tt.selected + " source=cli actual=" + tt.selected
			if !strings.Contains(text()[mark:], wantEffective) {
				t.Errorf("target effective approval report missing %q", wantEffective)
			}
			send("\r")
			select {
			case err := <-exited:
				finished = true
				must.NoErr(t, err)
			case <-deadline.C:
				t.Fatal("timeout quitting target")
			}
		})
	}
}
