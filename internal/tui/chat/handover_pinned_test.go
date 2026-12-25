package chat

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// TestCmdHandoverFileModeUsesSessionPromptPath ensures /handover reads the
// exact file this session's agent was told about via {{handover_path}} (as
// recorded in its persisted system prompt), even when another .md in the
// handover directory — e.g. from a concurrent session — has a newer
// modification time.
func TestCmdHandoverFileModeUsesSessionPromptPath(t *testing.T) {
	tmp := t.TempDir()
	oldWD, err := os.Getwd()
	must.NoErr(t, err, "Getwd")
	must.NoErr(t, os.Chdir(tmp), "Chdir")
	t.Cleanup(func() { _ = os.Chdir(oldWD) })
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "xdg-data"))

	planPath, err := session.GetHandoverPath(".", time.Now().Format("2006-01-02"))
	must.NoErr(t, err, "GetHandoverPath")
	must.NoErr(t, os.MkdirAll(filepath.Dir(planPath), 0o755), "MkdirAll")
	must.NoErr(t, os.WriteFile(planPath, []byte("the session plan"), 0o644), "WriteFile plan")

	// A concurrent session's document with a newer mtime must not shadow it.
	decoy := filepath.Join(filepath.Dir(planPath), "2026-01-01-other-session-plan.md")
	must.NoErr(t, os.WriteFile(decoy, []byte("someone else's plan"), 0o644), "WriteFile decoy")
	future := time.Now().Add(time.Hour)
	must.NoErr(t, os.Chtimes(decoy, future, future), "Chtimes")

	m := newFileHandoverTestModel(planPath, "prompt-path-handover")
	_, cmd := m.cmdHandover([]string{"@developer"})
	assertHandoverDocument(t, cmd, "the session plan")
}

// TestCmdHandoverFileModeIgnoresDecoyWhenPinnedUnwritten ensures that when
// the prompt names a pinned plan file that has not been written yet, file
// mode does NOT fall back to a newer .md from a concurrent session.
func TestCmdHandoverFileModeIgnoresDecoyWhenPinnedUnwritten(t *testing.T) {
	tmp := t.TempDir()
	oldWD, err := os.Getwd()
	must.NoErr(t, err, "Getwd")
	must.NoErr(t, os.Chdir(tmp), "Chdir")
	t.Cleanup(func() { _ = os.Chdir(oldWD) })
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "xdg-data"))

	planPath, err := session.GetHandoverPath(".", time.Now().Format("2006-01-02"))
	must.NoErr(t, err, "GetHandoverPath")
	must.NoErr(t, os.MkdirAll(filepath.Dir(planPath), 0o755), "MkdirAll")
	decoy := filepath.Join(filepath.Dir(planPath), "2026-01-01-other-session-plan.md")
	must.NoErr(t, os.WriteFile(decoy, []byte("someone else's plan"), 0o644), "WriteFile decoy")

	m := newFileHandoverTestModel(planPath, "unwritten-pinned")
	assertHandoverDoesNotComplete(t, m)
}

func TestCmdHandoverFileModeUsesBoundWorktreePath(t *testing.T) {
	processDir := t.TempDir()
	worktreeDir := t.TempDir()
	oldWD, err := os.Getwd()
	must.NoErr(t, err, "Getwd")
	must.NoErr(t, os.Chdir(processDir), "Chdir")
	t.Cleanup(func() { _ = os.Chdir(oldWD) })
	t.Setenv("XDG_DATA_HOME", filepath.Join(t.TempDir(), "xdg-data"))

	planPath, err := session.GetHandoverPath(worktreeDir, time.Now().Format("2006-01-02"))
	must.NoErr(t, err, "GetHandoverPath")
	must.NoErr(t, os.MkdirAll(filepath.Dir(planPath), 0o755), "MkdirAll plan")
	prettyPath := filepath.Join(filepath.Dir(planPath), "2026-07-10-worktree-plan.md")
	must.NoErr(t, os.WriteFile(prettyPath, []byte("the worktree plan"), 0o644), "WriteFile plan")
	must.NoErr(t, os.Symlink(filepath.Base(prettyPath), planPath), "Symlink plan")

	processHandoverDir, err := session.GetHandoverDir(processDir)
	must.NoErr(t, err, "GetHandoverDir process")
	must.NoErr(t, os.MkdirAll(processHandoverDir, 0o755), "MkdirAll decoy")
	decoy := filepath.Join(processHandoverDir, "2026-07-10-other-session-plan.md")
	must.NoErr(t, os.WriteFile(decoy, []byte("the process decoy"), 0o644), "WriteFile decoy")

	m := newFileHandoverTestModel(planPath, "worktree-pinned")
	m.sess.CWD = worktreeDir
	m.sess.WorktreeDir = worktreeDir
	assertHandoverDocument(t, handoverCommand(t, m), "the worktree plan")
}

func TestCmdHandoverFileModeBoundWorktreeUnwrittenNeverUsesProcessDecoy(t *testing.T) {
	processDir := t.TempDir()
	worktreeDir := t.TempDir()
	oldWD, _ := os.Getwd()
	must.NoErr(t, os.Chdir(processDir), "Chdir")
	t.Cleanup(func() { _ = os.Chdir(oldWD) })
	t.Setenv("XDG_DATA_HOME", filepath.Join(t.TempDir(), "xdg-data"))

	planPath, err := session.GetHandoverPath(worktreeDir, time.Now().Format("2006-01-02"))
	must.NoErr(t, err, "GetHandoverPath")
	processHandoverDir, _ := session.GetHandoverDir(processDir)
	must.NoErr(t, os.MkdirAll(processHandoverDir, 0o755), "MkdirAll")
	must.NoErr(t, os.WriteFile(filepath.Join(processHandoverDir, "2026-07-10-other-session-plan.md"), []byte("the process decoy"), 0o644), "WriteFile decoy")

	m := newFileHandoverTestModel(planPath, "worktree-unwritten")
	m.sess.CWD = worktreeDir
	m.sess.WorktreeDir = worktreeDir
	assertHandoverDoesNotComplete(t, m)
}

func TestResolveHandoverPathAfterWorktreeSwitchUsesOriginalProcessPath(t *testing.T) {
	processDir := t.TempDir()
	worktreeDir := t.TempDir()
	oldWD, _ := os.Getwd()
	must.NoErr(t, os.Chdir(processDir), "Chdir")
	t.Cleanup(func() { _ = os.Chdir(oldWD) })
	t.Setenv("XDG_DATA_HOME", filepath.Join(t.TempDir(), "xdg-data"))

	planPath, _ := session.GetHandoverPath(processDir, "2026-07-10")
	m := newFileHandoverTestModel(planPath, "switched")
	m.sess.CWD = worktreeDir
	m.sess.WorktreeDir = worktreeDir

	got, _, pinned, err := m.resolveHandoverPath(m.currentSystemPromptText())
	if err != nil || !pinned || got != planPath {
		t.Fatalf("resolveHandoverPath = (%q, %v, %v), want (%q, true, nil)", got, pinned, err, planPath)
	}
}

func TestApplyRuntimeDirectoryPreservesPinnedHandoverDocument(t *testing.T) {
	originalDir := t.TempDir()
	worktreeDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(t.TempDir(), "xdg-data"))

	originalPath, err := session.GetHandoverPath(originalDir, "2026-07-11")
	must.NoErr(t, err, "GetHandoverPath original")
	worktreePath, err := session.GetHandoverPath(worktreeDir, "2026-07-11")
	must.NoErr(t, err, "GetHandoverPath worktree")
	must.NoErr(t, os.MkdirAll(filepath.Dir(originalPath), 0o755), "MkdirAll")
	must.NoErr(t, os.WriteFile(originalPath, []byte("the original planner document"), 0o644), "WriteFile")

	m := newFileHandoverTestModel(originalPath, "runtime-switch-pinned")
	m.sess.CWD = originalDir
	m.config = &config.Config{}
	m.runtimeSystemContextResolver = func(_ *agents.Agent, _, _, dir string) (RuntimeSystemContext, error) {
		return RuntimeSystemContext{SystemPrompt: handoverAssignment(worktreePath) + "\n\nrefreshed cwd=" + dir}, nil
	}

	must.NoErr(t, m.applyRuntimeDirectory(worktreeDir, worktreeDir), "applyRuntimeDirectory")
	prompt := m.currentSystemPromptText()
	if !strings.Contains(prompt, originalPath) {
		t.Fatalf("refreshed prompt lost original handover path: %q", prompt)
	}
	if strings.Contains(prompt, worktreePath) {
		t.Fatalf("refreshed prompt retained newly generated handover path: %q", prompt)
	}
	if !strings.Contains(prompt, "refreshed cwd="+worktreeDir) {
		t.Fatalf("refreshed prompt lost worktree context: %q", prompt)
	}
	assertHandoverDocument(t, handoverCommand(t, m), "the original planner document")
}

func TestCarryPinnedHandoverPath(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", filepath.Join(t.TempDir(), "xdg-data"))
	oldPath, err := session.GetHandoverPath(t.TempDir(), "2026-07-11")
	must.NoErr(t, err)
	newPath, err := session.GetHandoverPath(t.TempDir(), "2026-07-11")
	must.NoErr(t, err)
	otherPath, err := session.GetHandoverPath(t.TempDir(), "2026-07-11")
	must.NoErr(t, err)

	tests := []struct {
		name      string
		oldPrompt string
		candidate string
		want      string
	}{
		{name: "no old assignment", oldPrompt: "legacy", candidate: handoverAssignment(newPath), want: handoverAssignment(newPath)},
		{name: "no candidate assignment", oldPrompt: handoverAssignment(oldPath), candidate: "refreshed context", want: "refreshed context"},
		{name: "ambiguous old assignment", oldPrompt: handoverAssignment(oldPath) + "\n" + handoverAssignment(otherPath), candidate: handoverAssignment(newPath), want: handoverAssignment(newPath)},
		{name: "ambiguous candidate assignment", oldPrompt: handoverAssignment(oldPath), candidate: handoverAssignment(newPath) + "\n" + handoverAssignment(otherPath), want: handoverAssignment(newPath) + "\n" + handoverAssignment(otherPath)},
		{name: "already matches", oldPrompt: handoverAssignment(oldPath), candidate: handoverAssignment(oldPath), want: handoverAssignment(oldPath)},
		{name: "replace exact generated path", oldPrompt: handoverAssignment(oldPath), candidate: "before " + handoverAssignment(newPath) + " after " + newPath, want: "before " + handoverAssignment(oldPath) + " after " + oldPath},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := carryPinnedHandoverPath(tt.oldPrompt, tt.candidate); got != tt.want {
				t.Fatalf("carryPinnedHandoverPath() = %q, want %q", got, tt.want)
			}
		})
	}
}

func handoverAssignment(path string) string {
	return "Your plan lives at exactly this path, decided upfront and fixed for this session:\n\n`" + path + "`"
}

func TestMaybeNameHandoverUsesBoundWorktreePath(t *testing.T) {
	processDir := t.TempDir()
	worktreeDir := t.TempDir()
	oldWD, _ := os.Getwd()
	must.NoErr(t, os.Chdir(processDir), "Chdir")
	t.Cleanup(func() { _ = os.Chdir(oldWD) })
	t.Setenv("XDG_DATA_HOME", filepath.Join(t.TempDir(), "xdg-data"))

	planPath, _ := session.GetHandoverPath(worktreeDir, "2026-07-10")
	m := newFileHandoverTestModel(planPath, "name-worktree")
	m.sess.CWD = worktreeDir
	m.sess.WorktreeDir = worktreeDir
	m.fastProvider = mockprovider.NewMockProvider("fast").AddTextResponse("worktree plan")

	cmd := m.maybeNameHandoverCmd("fix worktree handovers")
	if cmd == nil {
		t.Fatal("expected rename command")
	}
	msg := cmd()
	if done, ok := msg.(handoverRenameDoneMsg); !ok || done.err != nil {
		t.Fatalf("rename command = %#v", msg)
	}
	if fi, err := os.Lstat(planPath); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("worktree plan was not prettified: info=%v err=%v", fi, err)
	}
}

func TestMaybeRenameHandoverUsesBoundWorktreePath(t *testing.T) {
	processDir := t.TempDir()
	worktreeDir := t.TempDir()
	oldWD, _ := os.Getwd()
	must.NoErr(t, os.Chdir(processDir), "Chdir")
	t.Cleanup(func() { _ = os.Chdir(oldWD) })
	t.Setenv("XDG_DATA_HOME", filepath.Join(t.TempDir(), "xdg-data"))

	worktreeHandoverDir, _ := session.GetHandoverDir(worktreeDir)
	processHandoverDir, _ := session.GetHandoverDir(processDir)
	must.NoErr(t, os.MkdirAll(worktreeHandoverDir, 0o755), "MkdirAll worktree")
	must.NoErr(t, os.MkdirAll(processHandoverDir, 0o755), "MkdirAll process")
	planPath := filepath.Join(worktreeHandoverDir, "2026-07-10-amber-creek-bloom.md")
	must.NoErr(t, os.WriteFile(planPath, []byte(string(make([]byte, 1200))), 0o644), "WriteFile plan")
	decoy := filepath.Join(processHandoverDir, "2026-07-10-frost-cedar-oak.md")
	must.NoErr(t, os.WriteFile(decoy, []byte(string(make([]byte, 1200))), 0o644), "WriteFile decoy")

	m := newFileHandoverTestModel(planPath, "rename-worktree")
	m.sess.CWD = worktreeDir
	m.sess.WorktreeDir = worktreeDir
	m.fastProvider = mockprovider.NewMockProvider("fast").AddTextResponse("worktree handover")

	cmd := m.maybeRenameHandoverCmd()
	if cmd == nil {
		t.Fatal("expected rename command")
	}
	msg := cmd()
	if done, ok := msg.(handoverRenameDoneMsg); !ok || done.err != nil {
		t.Fatalf("rename command = %#v", msg)
	}
	if fi, err := os.Lstat(planPath); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("worktree plan was not renamed: info=%v err=%v", fi, err)
	}
	if fi, err := os.Lstat(decoy); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("process decoy was changed: info=%v err=%v", fi, err)
	}
}

func TestCmdHandoverFileModeLegacyPromptScansEffectiveDirectory(t *testing.T) {
	worktreeDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(t.TempDir(), "xdg-data"))
	handoverDir, err := session.GetHandoverDir(worktreeDir)
	must.NoErr(t, err, "GetHandoverDir")
	must.NoErr(t, os.MkdirAll(handoverDir, 0o755), "MkdirAll")
	legacyPath := filepath.Join(handoverDir, "2026-07-10-legacy-plan.md")
	must.NoErr(t, os.WriteFile(legacyPath, []byte("legacy session plan"), 0o644), "WriteFile")

	m := newFileHandoverTestModel("", "legacy-prompt")
	m.sess.CWD = worktreeDir
	m.sess.WorktreeDir = worktreeDir
	m.messages = []session.Message{*session.NewMessage(m.sess.ID, core.SystemText("Legacy planner prompt without an assigned path."), -1)}
	assertHandoverDocument(t, handoverCommand(t, m), "legacy session plan")
}

func newFileHandoverTestModel(planPath, id string) *Model {
	m := newTestChatModel(false)
	m.store = &mockStore{}
	m.config = &config.Config{}
	m.sess = &session.Session{ID: id, CreatedAt: time.Now().Add(-time.Minute)}
	m.agentName = "planner"
	m.currentAgent = &agents.Agent{Name: "planner", EnableHandover: true, HandoverMode: "file"}
	m.agentResolver = func(name string, cfg *config.Config) (*agents.Agent, error) {
		return &agents.Agent{Name: name, SystemPrompt: "You are target."}, nil
	}
	sysPrompt := handoverAssignment(planPath)
	m.messages = []session.Message{*session.NewMessage(m.sess.ID, core.SystemText(sysPrompt), -1)}
	return m
}

func handoverCommand(t *testing.T, m *Model) tea.Cmd {
	t.Helper()
	_, cmd := m.cmdHandover([]string{"@developer"})
	if cmd == nil {
		t.Fatal("expected handover command")
	}
	return cmd
}

func assertHandoverDocument(t *testing.T, cmd tea.Cmd, want string) {
	t.Helper()
	msg := cmd()
	done, ok := msg.(handoverDoneMsg)
	if !ok || done.result == nil {
		t.Fatalf("handover command returned %T, want handoverDoneMsg", msg)
	}
	if done.result.Document != want {
		t.Fatalf("handover document = %q, want %q", done.result.Document, want)
	}
}

func assertHandoverDoesNotComplete(t *testing.T, m *Model) {
	t.Helper()
	_, cmd := m.cmdHandover([]string{"@developer"})
	if cmd != nil {
		if done, ok := cmd().(handoverDoneMsg); ok && done.result != nil {
			t.Fatalf("handover must not proceed with another session's document: %q", done.result.Document)
		}
	}
}
