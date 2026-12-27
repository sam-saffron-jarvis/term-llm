package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/classify"
	"github.com/term-llm/term-llm/internal/greprerank"
	"github.com/term-llm/term-llm/internal/scratch"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestGrepNeverReranksScratchFiles(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	root := filepath.Join(t.TempDir(), "user-root")
	scope, err := scratch.NewScope(scratch.ScopeOptions{
		UserRoot:      root,
		StoreIdentity: "store",
		SessionID:     "sess-rerank",
	})
	must.NoErr(t, err)
	autoDir, err := scope.EnsureAutoDir()
	must.NoErr(t, err)
	must.NoErr(t, os.WriteFile(filepath.Join(autoDir, "1.stderr"), []byte("warn 1\nwarn 2\nwarn 3\n"), 0o600))

	fake := &rerankFake{fn: func(context.Context, classify.Request) (*classify.Response, error) {
		t.Fatal("external reranker must not be called for scratch files")
		return nil, nil
	}}
	approval := NewApprovalManager(NewToolPermissions())
	approval.SetApprovalMode(ModePrompt)
	approval.SetScratchScope(scope)

	tool := NewGrepTool(approval, DefaultOutputLimits())
	tool.reranker = greprerank.New(func() (classify.Backend, error) { return fake, nil }, "fake", greprerank.Options{Threshold: 0.1, MaxCandidates: 50})

	for _, target := range []string{"spill://1.stderr", filepath.Join(autoDir, "1.stderr")} {
		args, _ := json.Marshal(map[string]any{"path": target, "pattern": "warn", "intent": "find most important warning"})
		out, err := tool.Execute(context.Background(), args)
		must.NoErr(t, err)
		if out.IsError || !strings.Contains(out.Content, "warn 1") {
			t.Fatalf("grep %q = %+v", target, out)
		}
	}
	if len(fake.reqs) != 0 {
		t.Fatalf("reranker received %d requests for scratch files, want 0", len(fake.reqs))
	}
}
