package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/term-llm/term-llm/internal/filetrack"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/scratch"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type spyShellTrackingRecorder struct {
	mu           sync.Mutex
	recorded     []filetrack.ChangeRecord
	attributed   []filetrack.ChangeRecord
	observations []filetrack.FilesystemObservation
}

func (r *spyShellTrackingRecorder) RecordChange(_ context.Context, rec filetrack.ChangeRecord) *core.FileChange {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recorded = append(r.recorded, rec)
	return &core.FileChange{Path: rec.Path, Kind: rec.Provenance}
}

func (r *spyShellTrackingRecorder) RecordAttributedChange(_ context.Context, rec filetrack.ChangeRecord) (*core.FileChange, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.attributed = append(r.attributed, rec)
	return &core.FileChange{Path: rec.Path, Provenance: rec.Provenance}, nil
}

func (r *spyShellTrackingRecorder) RecordFilesystemObservation(_ context.Context, obs filetrack.FilesystemObservation) (*core.FilesystemObservationSummary, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.observations = append(r.observations, obs)
	return &core.FilesystemObservationSummary{
		Classification: obs.Classification,
		Root:           obs.Root,
		SampledPaths:   append([]string(nil), obs.SampledPaths...),
		CoverageStatus: obs.CoverageStatus,
	}, nil
}

func (r *spyShellTrackingRecorder) SessionPaths(context.Context, string) []string { return nil }
func (r *spyShellTrackingRecorder) MaxFileBytes() int                             { return 1 << 20 }

func TestShellTrackingExcludesOwnScratchBeforePersistence(t *testing.T) {
	if !scratch.Supported() {
		t.Skip("session scratch requires unix ownership checks")
	}
	workDir := t.TempDir()
	projectFile := filepath.Join(workDir, "project.txt")
	must.NoErr(t, os.WriteFile(projectFile, []byte("before\n"), 0o644))

	scratchRoot := filepath.Join(t.TempDir(), "scratch-root")
	scope, err := scratch.NewScope(scratch.ScopeOptions{
		UserRoot:      scratchRoot,
		StoreIdentity: "store-track",
		SessionID:     "sess-track",
		ReserveNumber: func(context.Context) (int64, error) { return 1, nil },
	})
	must.NoErr(t, err)
	scratchDir, err := scope.EnsureDir()
	must.NoErr(t, err)

	approval := NewApprovalManager(NewToolPermissions())
	approval.SetApprovalMode(ModeYolo)
	approval.SetScratchScope(scope)

	recorder := &spyShellTrackingRecorder{}
	shellTool := NewShellTool(approval, nil, DefaultOutputLimits())
	shellTool.setFileChangeRecorder(recorder)

	scratchNote := filepath.Join(scratchDir, "notes.log")
	scratchUnclaimed := filepath.Join(scratchDir, "unclaimed.log")
	ctx := core.ContextWithSessionID(context.Background(), "sess-track")
	out, err := shellTool.Execute(ctx, mustToolArgs(t, ShellArgs{
		Command:    `printf 'after\n' > project.txt && printf 'scratch1\n' > "$TERM_LLM_SCRATCH/notes.log" && printf 'scratch2\n' > "$TERM_LLM_SCRATCH/unclaimed.log"`,
		WorkingDir: workDir,
		AffectedPaths: []string{
			"project.txt",
			scratchNote,
			scratchUnclaimed,
			filepath.Join(scratchDir, "**"),
		},
		OutputClaims: []OutputClaim{
			{Path: "project.txt", Kind: filetrack.ClaimTransform},
		},
	}))
	must.NoErr(t, err)
	if out.IsError {
		t.Fatalf("shell command unexpectedly failed: %s", out.Content)
	}

	// Also verify that even if a shell command runs with working_dir inside own
	// scratch and declares a matching output claim, no change or observation is persisted.
	scratchOnlyOut, err := shellTool.Execute(ctx, mustToolArgs(t, ShellArgs{
		Command:       `printf 'claimed-in-scratch\n' > claimed.log`,
		WorkingDir:    scratchDir,
		AffectedPaths: []string{"claimed.log"},
		OutputClaims:  []OutputClaim{{Path: "claimed.log", Kind: filetrack.ClaimGenerate}},
	}))
	must.NoErr(t, err)
	if scratchOnlyOut.IsError {
		t.Fatalf("scratch working_dir shell failed: %s", scratchOnlyOut.Content)
	}
	if len(scratchOnlyOut.FileChanges) != 0 || len(scratchOnlyOut.FilesystemObservations) != 0 {
		t.Fatalf("scratch-only shell produced tracking output: changes=%+v obs=%+v", scratchOnlyOut.FileChanges, scratchOnlyOut.FilesystemObservations)
	}

	// Normal project tracking must be preserved.
	if len(out.FileChanges) != 1 || out.FileChanges[0].Path != projectFile {
		t.Fatalf("out.FileChanges = %+v, want only %s", out.FileChanges, projectFile)
	}
	if len(recorder.attributed) != 1 || recorder.attributed[0].Path != projectFile {
		t.Fatalf("persisted attributed changes = %+v, want only %s", recorder.attributed, projectFile)
	}
	if len(recorder.recorded) != 0 {
		t.Fatalf("unexpected legacy recorded changes = %+v", recorder.recorded)
	}

	// No persisted observation may reference own scratch files (neither unclaimed nor claim_noop).
	for _, obs := range recorder.observations {
		for _, p := range obs.SampledPaths {
			if strings.HasPrefix(filepath.Clean(p), filepath.Clean(scratchDir)) {
				t.Fatalf("persisted observation leaked scratch path %q: %+v", p, obs)
			}
		}
		if strings.HasPrefix(filepath.Clean(obs.Root), filepath.Clean(scratchDir)) {
			t.Fatalf("persisted observation leaked scratch root: %+v", obs)
		}
		for _, v := range obs.Details {
			if s, ok := v.(string); ok && strings.Contains(s, scratchDir) {
				t.Fatalf("persisted observation detail leaked scratch reference: %+v", obs)
			}
		}
	}
	for _, obs := range out.FilesystemObservations {
		for _, p := range obs.SampledPaths {
			if strings.HasPrefix(filepath.Clean(p), filepath.Clean(scratchDir)) {
				t.Fatalf("tool output observation leaked scratch path %q: %+v", p, obs)
			}
		}
		if strings.HasPrefix(filepath.Clean(obs.Root), filepath.Clean(scratchDir)) {
			t.Fatalf("tool output observation leaked scratch root: %+v", obs)
		}
	}
}
