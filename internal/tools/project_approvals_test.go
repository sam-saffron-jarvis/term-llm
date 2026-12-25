package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestLoadProjectApprovals_EmptyRoot(t *testing.T) {
	pa, err := LoadProjectApprovals("")
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if pa != nil {
		t.Error("expected nil for empty root")
	}
}

func TestLoadProjectApprovals_NewProject(t *testing.T) {
	// Use a temp directory as the "repo root"
	tempDir, err := os.MkdirTemp("", "test-repo-*")
	must.NoErr(t, err, "failed to create temp dir")
	defer os.RemoveAll(tempDir)

	// Override XDG_CONFIG_HOME to use temp directory for storage
	configDir, err := os.MkdirTemp("", "test-config-*")
	must.NoErr(t, err, "failed to create config dir")
	defer os.RemoveAll(configDir)

	oldXDG := os.Getenv("XDG_CONFIG_HOME")
	os.Setenv("XDG_CONFIG_HOME", configDir)
	defer os.Setenv("XDG_CONFIG_HOME", oldXDG)

	pa, err := LoadProjectApprovals(tempDir)
	must.NoErr(t, err)
	if pa == nil {
		t.Fatal("expected non-nil ProjectApprovals")
	}

	// Check defaults
	if pa.IsReadApproved() {
		t.Error("new project should not have read approved")
	}
	if pa.IsWriteApproved() {
		t.Error("new project should not have write approved")
	}
	if pa.RepoRoot != tempDir {
		t.Errorf("expected RepoRoot=%s, got %s", tempDir, pa.RepoRoot)
	}
	if pa.RepoName != filepath.Base(tempDir) {
		t.Errorf("expected RepoName=%s, got %s", filepath.Base(tempDir), pa.RepoName)
	}
}

func TestProjectApprovals_PersistApproval(t *testing.T) {
	for _, kind := range []string{"read", "write"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			repo := t.TempDir()
			approvals, err := LoadProjectApprovals(repo)
			must.NoErr(t, err, "LoadProjectApprovals")
			if kind == "read" {
				err = approvals.ApproveRead()
			} else {
				err = approvals.ApproveWrite()
			}
			if err != nil {
				t.Fatalf("approve %s: %v", kind, err)
			}
			if approvals.IsReadApproved() != (kind == "read") || approvals.IsWriteApproved() != (kind == "write") {
				t.Fatalf("approval state after %s: read=%v write=%v", kind, approvals.IsReadApproved(), approvals.IsWriteApproved())
			}
			reloaded, err := LoadProjectApprovals(repo)
			must.NoErr(t, err, "reload")
			if reloaded.IsReadApproved() != (kind == "read") || reloaded.IsWriteApproved() != (kind == "write") {
				t.Fatalf("persisted %s state: read=%v write=%v", kind, reloaded.IsReadApproved(), reloaded.IsWriteApproved())
			}
		})
	}
}

func TestProjectApprovals_IsPathApproved(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "test-repo-*")
	must.NoErr(t, err, "failed to create temp dir")
	defer os.RemoveAll(tempDir)

	configDir, err := os.MkdirTemp("", "test-config-*")
	must.NoErr(t, err, "failed to create config dir")
	defer os.RemoveAll(configDir)

	oldXDG := os.Getenv("XDG_CONFIG_HOME")
	os.Setenv("XDG_CONFIG_HOME", configDir)
	defer os.Setenv("XDG_CONFIG_HOME", oldXDG)

	pa, err := LoadProjectApprovals(tempDir)
	must.NoErr(t, err)

	testFile := filepath.Join(tempDir, "src", "main.go")

	// Initially not approved
	if pa.IsPathApproved(testFile, false) {
		t.Error("path should not be approved initially")
	}

	// Approve read for entire repo
	must.NoErr(t, pa.ApproveRead(), "ApproveRead failed")

	// Now should be approved for read
	if !pa.IsPathApproved(testFile, false) {
		t.Error("path should be approved for read after repo approval")
	}

	// But not for write
	if pa.IsPathApproved(testFile, true) {
		t.Error("path should not be approved for write (only read was approved)")
	}

	// Approve write
	must.NoErr(t, pa.ApproveWrite(), "ApproveWrite failed")

	// Now should be approved for write too
	if !pa.IsPathApproved(testFile, true) {
		t.Error("path should be approved for write after write approval")
	}
}

func TestProjectApprovals_IsPathApproved_IndividualPaths(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "test-repo-*")
	must.NoErr(t, err, "failed to create temp dir")
	defer os.RemoveAll(tempDir)

	configDir, err := os.MkdirTemp("", "test-config-*")
	must.NoErr(t, err, "failed to create config dir")
	defer os.RemoveAll(configDir)

	oldXDG := os.Getenv("XDG_CONFIG_HOME")
	os.Setenv("XDG_CONFIG_HOME", configDir)
	defer os.Setenv("XDG_CONFIG_HOME", oldXDG)

	pa, err := LoadProjectApprovals(tempDir)
	must.NoErr(t, err)

	// Approve a specific directory
	srcDir := filepath.Join(tempDir, "src")
	must.NoErr(t, os.MkdirAll(srcDir, 0755), "mkdir src dir")
	mainFile := filepath.Join(srcDir, "main.go")
	must.NoErr(t, os.WriteFile(mainFile, []byte("package main"), 0644), "write main.go")
	must.NoErr(t, pa.ApprovePath(srcDir), "ApprovePath failed")

	// File in approved directory should be approved
	if !pa.IsPathApproved(mainFile, false) {
		t.Error("file in approved directory should be approved")
	}

	// File outside approved directory should not be approved
	if pa.IsPathApproved(filepath.Join(tempDir, "other", "file.go"), false) {
		t.Error("file outside approved directory should not be approved")
	}

	// Verify persistence
	pa2, err := LoadProjectApprovals(tempDir)
	must.NoErr(t, err, "reload failed")
	if !pa2.IsPathApproved(mainFile, false) {
		t.Error("path approval should persist after reload")
	}
}

func TestProjectApprovals_IsPathApproved_RejectsSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink test not supported on Windows")
	}

	repoRoot := t.TempDir()
	configDir := t.TempDir()

	oldXDG := os.Getenv("XDG_CONFIG_HOME")
	os.Setenv("XDG_CONFIG_HOME", configDir)
	defer os.Setenv("XDG_CONFIG_HOME", oldXDG)

	approvedDir := filepath.Join(repoRoot, "approved")
	outsideDir := t.TempDir()
	must.NoErr(t, os.MkdirAll(approvedDir, 0755), "mkdir approved")
	secret := filepath.Join(outsideDir, "secret.txt")
	must.NoErr(t, os.WriteFile(secret, []byte("secret"), 0644), "write secret")
	link := filepath.Join(approvedDir, "secret-link.txt")
	must.NoErr(t, os.Symlink(secret, link), "symlink")

	pa, err := LoadProjectApprovals(repoRoot)
	must.NoErr(t, err)
	must.NoErr(t, pa.ApprovePath(approvedDir), "ApprovePath failed")
	if pa.IsPathApproved(link, false) {
		t.Fatal("symlink escape should not inherit project path approval")
	}
}

func TestProjectApprovals_ShellPatterns(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "test-repo-*")
	must.NoErr(t, err, "failed to create temp dir")
	defer os.RemoveAll(tempDir)

	configDir, err := os.MkdirTemp("", "test-config-*")
	must.NoErr(t, err, "failed to create config dir")
	defer os.RemoveAll(configDir)

	oldXDG := os.Getenv("XDG_CONFIG_HOME")
	os.Setenv("XDG_CONFIG_HOME", configDir)
	defer os.Setenv("XDG_CONFIG_HOME", oldXDG)

	pa, err := LoadProjectApprovals(tempDir)
	must.NoErr(t, err)

	// Initially no patterns approved
	if unfilteredProjectShellAllowedForTest(pa, "go test ./...") {
		t.Error("command should not be approved initially")
	}

	// Approve a pattern
	must.NoErr(t, pa.ApproveShellPattern("go test *"), "ApproveShellPattern failed")

	// Matching command should be approved
	if !unfilteredProjectShellAllowedForTest(pa, "go test ./...") {
		t.Error("matching command should be approved")
	}

	// Non-matching command should not be approved
	if unfilteredProjectShellAllowedForTest(pa, "go build ./...") {
		t.Error("non-matching command should not be approved")
	}

	// Verify persistence
	pa2, err := LoadProjectApprovals(tempDir)
	must.NoErr(t, err, "reload failed")
	if !unfilteredProjectShellAllowedForTest(pa2, "go test ./...") {
		t.Error("shell pattern should persist after reload")
	}
}

// Compound commands should be approved when every segment is covered by some
// approved pattern, even if no single pattern matches the entire command.
func TestProjectApprovals_CompoundShellPatterns(t *testing.T) {
	tempDir := t.TempDir()
	configDir := filepath.Join(tempDir, "config")

	oldXDG := os.Getenv("XDG_CONFIG_HOME")
	os.Setenv("XDG_CONFIG_HOME", configDir)
	defer os.Setenv("XDG_CONFIG_HOME", oldXDG)

	pa, err := LoadProjectApprovals(tempDir)
	must.NoErr(t, err)

	must.NoErr(t, pa.ApproveShellPattern("gh *"), "ApproveShellPattern gh failed")
	must.NoErr(t, pa.ApproveShellPattern("echo *"), "ApproveShellPattern echo failed")

	cmd := `gh pr view 1 --json title && echo "---DIFF---" && gh pr diff 1`
	if !unfilteredProjectShellAllowedForTest(pa, cmd) {
		t.Errorf("compound command covered by approved patterns should be approved: %q", cmd)
	}

	// A segment that is not covered should still cause rejection.
	unsafe := `gh pr view 1 && rm -rf /tmp/foo`
	if unfilteredProjectShellAllowedForTest(pa, unsafe) {
		t.Errorf("compound command with uncovered segment must NOT be approved: %q", unsafe)
	}
}

func TestProjectApprovals_NilSafe(t *testing.T) {
	var pa *ProjectApprovals

	// All methods should be safe to call on nil
	if pa.IsReadApproved() {
		t.Error("nil.IsReadApproved should return false")
	}
	if pa.IsWriteApproved() {
		t.Error("nil.IsWriteApproved should return false")
	}
	if pa.IsPathApproved("/some/path", false) {
		t.Error("nil.IsPathApproved should return false")
	}
	if unfilteredProjectShellAllowedForTest(pa, "some command") {
		t.Error("nil project shell patterns should not match")
	}

	// These should not panic
	_ = pa.ApproveRead()
	_ = pa.ApproveWrite()
	_ = pa.ApprovePath("/some/path")
	_ = pa.ApproveShellPattern("some pattern")
	_ = pa.Save()
}

func TestProjectApprovals_DuplicateApprovals(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "test-repo-*")
	must.NoErr(t, err, "failed to create temp dir")
	defer os.RemoveAll(tempDir)

	configDir, err := os.MkdirTemp("", "test-config-*")
	must.NoErr(t, err, "failed to create config dir")
	defer os.RemoveAll(configDir)

	oldXDG := os.Getenv("XDG_CONFIG_HOME")
	os.Setenv("XDG_CONFIG_HOME", configDir)
	defer os.Setenv("XDG_CONFIG_HOME", oldXDG)

	pa, err := LoadProjectApprovals(tempDir)
	must.NoErr(t, err)

	// Approve same path multiple times
	path := filepath.Join(tempDir, "src")
	must.NoErr(t, pa.ApprovePath(path), "ApprovePath failed")
	must.NoErr(t, pa.ApprovePath(path), "ApprovePath (duplicate) failed")

	// Should only have one entry
	if len(pa.ApprovedPaths) != 1 {
		t.Errorf("expected 1 approved path, got %d", len(pa.ApprovedPaths))
	}

	// Same for shell patterns
	must.NoErr(t, pa.ApproveShellPattern("go test *"), "ApproveShellPattern failed")
	must.NoErr(t, pa.ApproveShellPattern("go test *"), "ApproveShellPattern (duplicate) failed")

	if len(pa.ShellPatterns) != 1 {
		t.Errorf("expected 1 shell pattern, got %d", len(pa.ShellPatterns))
	}
}

func TestGenerateShellPattern(t *testing.T) {
	tests := []struct {
		command string
		want    string
	}{
		{"go test ./...", "go test *"},
		{"npm install lodash", "npm install *"},
		{"git status", "git status *"},
		{"make", "make"},
		{"python script.py arg1 arg2", "python *"},
		{"ls", "ls"},
		{"ls -la", "ls *"},
	}

	for _, tt := range tests {
		t.Run(tt.command, func(t *testing.T) {
			got := GenerateShellPattern(tt.command)
			if got != tt.want {
				t.Errorf("GenerateShellPattern(%q) = %q, want %q", tt.command, got, tt.want)
			}
		})
	}
}

func TestProjectApprovals_StorageLocation(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "test-repo-*")
	must.NoErr(t, err, "failed to create temp dir")
	defer os.RemoveAll(tempDir)

	configDir, err := os.MkdirTemp("", "test-config-*")
	must.NoErr(t, err, "failed to create config dir")
	defer os.RemoveAll(configDir)

	oldXDG := os.Getenv("XDG_CONFIG_HOME")
	os.Setenv("XDG_CONFIG_HOME", configDir)
	defer os.Setenv("XDG_CONFIG_HOME", oldXDG)

	pa, err := LoadProjectApprovals(tempDir)
	must.NoErr(t, err)

	// Save something
	must.NoErr(t, pa.ApproveRead(), "ApproveRead failed")

	repoSlug := slugifyApprovalPathPart(filepath.Base(tempDir))
	contextSlug := slugifyApprovalPathPart(filepath.Base(filepath.Dir(tempDir)))
	wantPath := filepath.Join(
		configDir,
		"term-llm",
		"projects",
		repoSlug,
		contextSlug+"-"+GetGitRepoID(tempDir)[:approvalRepoIDPrefixLen]+".yaml",
	)
	if pa.filePath != wantPath {
		t.Fatalf("approval file path = %q, want %q", pa.filePath, wantPath)
	}

	if _, err := os.Stat(wantPath); err != nil {
		t.Fatalf("expected approval file at %s: %v", wantPath, err)
	}
}

func TestProjectApprovals_StorageLocationHumanReadable(t *testing.T) {
	configDir := t.TempDir()

	oldXDG := os.Getenv("XDG_CONFIG_HOME")
	os.Setenv("XDG_CONFIG_HOME", configDir)
	defer os.Setenv("XDG_CONFIG_HOME", oldXDG)

	repoRoot := filepath.Join(string(filepath.Separator), "home", "dev", "Source", "term-llm")
	got, err := projectApprovalsFilePath(repoRoot)
	must.NoErr(t, err, "projectApprovalsFilePath failed")

	want := filepath.Join(
		configDir,
		"term-llm",
		"projects",
		"term-llm",
		"source-"+GetGitRepoID(repoRoot)[:approvalRepoIDPrefixLen]+".yaml",
	)
	if got != want {
		t.Fatalf("projectApprovalsFilePath = %q, want %q", got, want)
	}
}

func TestSlugifyApprovalPathPart(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{name: "empty", value: "", want: ""},
		{name: "all punctuation", value: "!!!", want: ""},
		{name: "trim and collapse separators", value: "  Foo__Bar...Baz  ", want: "foo-bar-baz"},
		{name: "leading trailing separators", value: "---foo---", want: "foo"},
		{name: "spaces", value: "My Project Name", want: "my-project-name"},
		{name: "unicode letters", value: "Café Déjà Vu", want: "café-déjà-vu"},
		{name: "unsupported punctuation removed", value: "foo+bar/baz", want: "foobarbaz"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := slugifyApprovalPathPart(tt.value); got != tt.want {
				t.Fatalf("slugifyApprovalPathPart(%q) = %q, want %q", tt.value, got, tt.want)
			}
		})
	}
}

func TestProjectApprovals_StorageLocationRootFallback(t *testing.T) {
	configDir := t.TempDir()

	oldXDG := os.Getenv("XDG_CONFIG_HOME")
	os.Setenv("XDG_CONFIG_HOME", configDir)
	defer os.Setenv("XDG_CONFIG_HOME", oldXDG)

	repoRoot := filepath.Clean(string(filepath.Separator))
	absRoot, err := filepath.Abs(repoRoot)
	must.NoErr(t, err, "filepath.Abs failed")
	absRoot = filepath.Clean(absRoot)

	got, err := projectApprovalsFilePath(repoRoot)
	must.NoErr(t, err, "projectApprovalsFilePath failed")

	want := filepath.Join(
		configDir,
		"term-llm",
		"projects",
		"repo",
		"root-"+GetGitRepoID(absRoot)[:approvalRepoIDPrefixLen]+".yaml",
	)
	if got != want {
		t.Fatalf("projectApprovalsFilePath = %q, want %q", got, want)
	}
}

func TestProjectApprovals_StorageLocationIdenticalSlugsDistinctFiles(t *testing.T) {
	configDir := t.TempDir()

	oldXDG := os.Getenv("XDG_CONFIG_HOME")
	os.Setenv("XDG_CONFIG_HOME", configDir)
	defer os.Setenv("XDG_CONFIG_HOME", oldXDG)

	root := t.TempDir()
	repoRoot1 := filepath.Join(root, "one", "Source", "term-llm")
	repoRoot2 := filepath.Join(root, "two", "Source", "term-llm")

	got1, err := projectApprovalsFilePath(repoRoot1)
	if err != nil {
		t.Fatalf("projectApprovalsFilePath(%q) failed: %v", repoRoot1, err)
	}
	got2, err := projectApprovalsFilePath(repoRoot2)
	if err != nil {
		t.Fatalf("projectApprovalsFilePath(%q) failed: %v", repoRoot2, err)
	}

	if got1 == got2 {
		t.Fatalf("projectApprovalsFilePath produced same path for distinct repos with identical slugs: %q", got1)
	}

	want1 := filepath.Join(
		configDir,
		"term-llm",
		"projects",
		"term-llm",
		"source-"+GetGitRepoID(repoRoot1)[:approvalRepoIDPrefixLen]+".yaml",
	)
	if got1 != want1 {
		t.Fatalf("projectApprovalsFilePath(%q) = %q, want %q", repoRoot1, got1, want1)
	}

	want2 := filepath.Join(
		configDir,
		"term-llm",
		"projects",
		"term-llm",
		"source-"+GetGitRepoID(repoRoot2)[:approvalRepoIDPrefixLen]+".yaml",
	)
	if got2 != want2 {
		t.Fatalf("projectApprovalsFilePath(%q) = %q, want %q", repoRoot2, got2, want2)
	}
}
