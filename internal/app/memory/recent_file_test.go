package memory

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	memorydb "github.com/term-llm/term-llm/internal/memory"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestWithLockedRecentFile_SerializesConcurrentAccess(t *testing.T) {
	recentPath := filepath.Join(t.TempDir(), "memory", "recent.md")

	firstAcquired := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondAcquired := make(chan struct{})
	errCh := make(chan error, 2)

	go func() {
		errCh <- withLockedRecentFile(recentPath, func() error {
			close(firstAcquired)
			<-releaseFirst
			return nil
		})
	}()

	select {
	case <-firstAcquired:
	case <-time.After(2 * time.Second):
		t.Fatal("first lock was not acquired")
	}

	go func() {
		errCh <- withLockedRecentFile(recentPath, func() error {
			close(secondAcquired)
			return nil
		})
	}()

	select {
	case <-secondAcquired:
		t.Fatal("second lock acquired before first lock released")
	case <-time.After(150 * time.Millisecond):
	}

	close(releaseFirst)

	select {
	case <-secondAcquired:
	case <-time.After(2 * time.Second):
		t.Fatal("second lock was not acquired after first lock released")
	}

	for range 2 {
		must.NoErr(t, <-errCh, "withLockedRecentFile")
	}
}

func TestMemoryPromoteRechecksCutoffAfterWaitingForRecentLock(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	agentDir := filepath.Join(tmp, "agent")
	must.NoErr(t, os.MkdirAll(filepath.Join(agentDir, "memory"), 0o755), "MkdirAll")
	must.NoErr(t, os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte("name: promote-test\ndescription: test\n"), 0o644), "write agent.yaml")
	recentPath := filepath.Join(agentDir, "memory", "recent.md")
	must.NoErr(t, os.WriteFile(recentPath, []byte("### Rules and preferences\n\n- old recent [2026-12-01]\n"), 0o644), "write recent.md")

	store, err := memorydb.NewStore(memorydb.Config{Path: filepath.Join(tmp, "memory.db")})
	must.NoErr(t, err, "NewStore")
	defer store.Close()

	oldCutoff := time.Now().Add(-2 * time.Hour).UTC()
	fragTime := time.Now().Add(-1 * time.Hour).UTC()
	must.NoErr(t, store.SetMeta(ctx, memoryPromoteMetaKey(agentDir), oldCutoff.Format(time.RFC3339)), "SetMeta old cutoff")
	must.NoErr(t, store.CreateFragment(ctx, &memorydb.Fragment{
		Agent:     agentDir,
		Path:      "fragments/new.md",
		Content:   "new fact",
		CreatedAt: fragTime,
		UpdatedAt: fragTime,
	}), "CreateFragment")

	firstAcquired := make(chan struct{})
	releaseFirst := make(chan struct{})
	firstErr := make(chan error, 1)
	go func() {
		firstErr <- withLockedRecentFile(recentPath, func() error {
			close(firstAcquired)
			<-releaseFirst
			return nil
		})
	}()
	select {
	case <-firstAcquired:
	case <-time.After(2 * time.Second):
		t.Fatal("first lock was not acquired")
	}

	provider := mockprovider.NewMockProvider("memory-promote-race")
	eng := engine.NewEngine(provider, nil)
	runDone := make(chan struct {
		count int
		err   error
	}, 1)
	go func() {
		count, err := runMemoryPromoteFlow(ctx, testEnv("", ""), &config.Config{}, eng, store, memoryPromoteOptions{
			Agent:        agentDir,
			QuietNothing: true,
		})
		runDone <- struct {
			count int
			err   error
		}{count: count, err: err}
	}()

	select {
	case res := <-runDone:
		t.Fatalf("promote flow completed before lock was released: count=%d err=%v", res.count, res.err)
	case <-time.After(150 * time.Millisecond):
	}

	advancedCutoff := time.Now().UTC()
	must.NoErr(t, store.SetMeta(ctx, memoryPromoteMetaKey(agentDir), advancedCutoff.Format(time.RFC3339)), "SetMeta advanced cutoff")
	close(releaseFirst)

	must.NoErr(t, <-firstErr, "first withLockedRecentFile")
	select {
	case res := <-runDone:
		must.NoErr(t, res.err, "runMemoryPromoteFlow")
		if res.count != 0 {
			t.Fatalf("promoted count = %d, want 0 after cutoff advanced while waiting for lock", res.count)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("promote flow did not complete after lock release")
	}
	if provider.CurrentTurn() != 0 {
		t.Fatalf("provider was called despite no fragments after rechecked cutoff")
	}
}

func TestWriteRecentFileAtomically_ReplacesContentWithoutLeakingTemps(t *testing.T) {
	dir := t.TempDir()
	recentPath := filepath.Join(dir, "recent.md")
	must.NoErr(t, os.WriteFile(recentPath, []byte("old"), 0o600), "seed recent.md")

	before, err := os.Stat(recentPath)
	must.NoErr(t, err)
	must.NoErr(t, writeRecentFileAtomically(recentPath, "new content", func() error { return nil }), "writeRecentFileAtomically")

	data, err := os.ReadFile(recentPath)
	must.NoErr(t, err, "read recent.md")
	if string(data) != "new content" {
		t.Fatalf("got %q, want %q", string(data), "new content")
	}

	info, err := os.Stat(recentPath)
	must.NoErr(t, err, "stat recent.md")
	if got, want := info.Mode().Perm(), before.Mode().Perm(); got != want {
		t.Fatalf("mode = %o, want the original %o", got, want)
	}

	leftovers, err := filepath.Glob(filepath.Join(dir, ".recent.md.*.tmp"))
	must.NoErr(t, err, "glob temp files")
	if len(leftovers) != 0 {
		t.Fatalf("unexpected temp files left behind: %v", leftovers)
	}
}
