package commitworkflow

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/gitcommit"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

var commitWorkflowRepoTemplate string

func TestMain(m *testing.M) {
	tmpRoot, err := os.MkdirTemp("", "term-llm-commitworkflow-test-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create temp dir: %v\n", err)
		os.Exit(1)
	}
	commitWorkflowRepoTemplate = filepath.Join(tmpRoot, "repo")
	if err := os.MkdirAll(commitWorkflowRepoTemplate, 0o755); err != nil {
		_ = os.RemoveAll(tmpRoot)
		fmt.Fprintf(os.Stderr, "mkdir template: %v\n", err)
		os.Exit(1)
	}
	runTemplateGit := func(args ...string) error {
		cmd := exec.Command("git", append([]string{"-C", commitWorkflowRepoTemplate}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %v: %w: %s", args, err, out)
		}
		return nil
	}
	if err := os.WriteFile(filepath.Join(commitWorkflowRepoTemplate, "base.txt"), []byte("base\n"), 0644); err != nil {
		_ = os.RemoveAll(tmpRoot)
		fmt.Fprintf(os.Stderr, "write base.txt: %v\n", err)
		os.Exit(1)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
		{"add", "-A"},
		{"commit", "-qm", "base"},
	} {
		if err := runTemplateGit(args...); err != nil {
			_ = os.RemoveAll(tmpRoot)
			fmt.Fprintf(os.Stderr, "init template: %v\n", err)
			os.Exit(1)
		}
	}
	if err := os.WriteFile(filepath.Join(commitWorkflowRepoTemplate, "base.txt"), []byte("changed\n"), 0644); err != nil {
		_ = os.RemoveAll(tmpRoot)
		fmt.Fprintf(os.Stderr, "write changed base.txt: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile(filepath.Join(commitWorkflowRepoTemplate, "other.txt"), []byte("other\n"), 0644); err != nil {
		_ = os.RemoveAll(tmpRoot)
		fmt.Fprintf(os.Stderr, "write other.txt: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(tmpRoot)
	os.Exit(code)
}

type fakeRunner struct {
	output  string
	err     error
	request runpkg.ChildRunRequest
}

func (f *fakeRunner) ResolveChildAgent(name string) (runpkg.ChildAgentMetadata, error) {
	return runpkg.ChildAgentMetadata{Name: name, Source: "test"}, nil
}
func (f *fakeRunner) RunChild(_ context.Context, request runpkg.ChildRunRequest, _ runpkg.ChildRunEventCallback) (runpkg.ChildRunResult, error) {
	f.request = request
	return runpkg.ChildRunResult{RunID: request.RunID, Output: f.output, Provider: "test", Model: "model", StartedAt: time.Now(), CompletedAt: time.Now()}, f.err
}
func setup(t *testing.T) (string, gitcommit.RepositoryState) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	must.NoErr(t, os.CopyFS(dir, os.DirFS(commitWorkflowRepoTemplate)))
	repo, err := gitcommit.Open(context.Background(), dir)
	must.NoErr(t, err)
	state, err := repo.Inspect(context.Background())
	must.NoErr(t, err)
	return dir, state
}

func TestPlanScopeUsesHostOverlayAndValidatesPaths(t *testing.T) {
	t.Parallel()
	dir, state := setup(t)
	payload, _ := json.Marshal(ScopeProposal{Mode: ScopeSelected, IncludePaths: []string{"base.txt"}, Summary: "base only"})
	runner := &fakeRunner{output: string(payload)}
	proposal, meta, err := New().PlanScope(context.Background(), Request{CheckoutDir: dir, AgentName: "custom", Intent: "only base", ExpectedFingerprint: state.Fingerprint, ExpectedStatusToken: state.StatusToken, Runner: runner})
	must.NoErr(t, err)
	if proposal.Mode != ScopeSelected || meta.AgentSource != "test" {
		t.Fatalf("proposal=%+v meta=%+v", proposal, meta)
	}
	if runner.request.Kind != runpkg.ChildRunCommitScope || !runner.request.SkipOnComplete || !runner.request.DisableTools || runner.request.OutputTool.Name != "propose_commit_scope" || runner.request.MaxTurnsOverride == 0 {
		t.Fatalf("request=%+v", runner.request)
	}
	runner.output = `{"mode":"selected","include_paths":["invented.txt"],"summary":"bad"}`
	_, _, err = New().PlanScope(context.Background(), Request{CheckoutDir: dir, Intent: "only invented", ExpectedFingerprint: state.Fingerprint, ExpectedStatusToken: state.StatusToken, Runner: runner})
	if err == nil {
		t.Fatal("hallucinated path accepted")
	}
}

func TestDraftMessageIsStagedOnlyAndEmptyFails(t *testing.T) {
	t.Parallel()
	dir, state := setup(t)
	repo, _ := gitcommit.Open(context.Background(), dir)
	staged, err := repo.Stage(context.Background(), gitcommit.StageRequest{Mode: gitcommit.StageAll, StatusToken: state.StatusToken}, state.Fingerprint)
	must.NoErr(t, err)
	runner := &fakeRunner{output: "Change base behavior\n\nExplain it."}
	message, _, err := New().DraftMessage(context.Background(), Request{CheckoutDir: dir, ExpectedFingerprint: staged.Fingerprint, Runner: runner})
	must.NoErr(t, err)
	if message != runner.output || runner.request.Kind != runpkg.ChildRunCommitDraft || runner.request.OutputTool.Param != "message" || !runner.request.SkipOnComplete {
		t.Fatalf("message=%q request=%+v", message, runner.request)
	}
	runner.output = " \n"
	if _, _, err := New().DraftMessage(context.Background(), Request{CheckoutDir: dir, ExpectedFingerprint: staged.Fingerprint, Runner: runner}); err == nil {
		t.Fatal("empty message accepted")
	}
}
