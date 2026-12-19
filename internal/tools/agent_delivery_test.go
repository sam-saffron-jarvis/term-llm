package tools

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentrun"
)

func TestAgentCompletionCollectionSuppressesWakeAndPreservesMedia(t *testing.T) {
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "session.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	child := &mediaRunner{lifecycleRunner: &lifecycleRunner{entered: make(chan string, 1), release: make(chan struct{})}, path: filepath.Join(t.TempDir(), "generated.png")}
	tool := NewSpawnAgentTool(SpawnConfig{MaxParallel: 1, MaxDepth: 2}, 0)
	tool.SetRunner(&mediaPersistentRunner{mediaRunner: child, store: store})
	wake := make(chan string, 1)
	ctx := core.ContextWithSessionID(context.Background(), "parent")
	ctx = ContextWithQueueAgentOrigin(ctx, QueueAgentOriginContext{Origin: QueueAgentOriginWeb, SessionID: "parent"})
	ctx = ContextWithAgentCompletionWake(ctx, func(parent string) { wake <- parent })
	spawned := lifecycleResult(t, lifecycleCall(t, tool, ctx, `{"agent_name":"developer","prompt":"draw","notify_when_done":true,"wait":0}`))
	<-child.entered
	close(child.release)
	waitCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := tool.Drain(waitCtx); err != nil {
		t.Fatal(err)
	}
	// Drain waits for the child to finish, not for the wake callback that
	// runs after completion. Wait for that callback's own signal.
	select {
	case parent := <-wake:
		if parent != "parent" {
			t.Fatalf("wrong wake target %q", parent)
		}
	case <-waitCtx.Done():
		t.Fatalf("completion did not wake parent: %v", waitCtx.Err())
	}
	// Simulate process restart: in-memory media is lost, but the uncollected
	// persisted artifact remains available through wait_agent.
	stored, err := store.GetAgentRun(ctx, spawned.AgentID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Media) != 1 || !stored.CollectedAt.IsZero() {
		t.Fatalf("media not persisted before restart: %+v", stored)
	}
	processAgentEntries.Delete(spawned.AgentID)
	next := NewSpawnAgentTool(SpawnConfig{MaxParallel: 1, MaxDepth: 2}, 0)
	next.SetRunner(&persistentLifecycleRunner{lifecycleRunner: &lifecycleRunner{}, store: store})
	out := lifecycleCall(t, &agentControlTool{name: WaitAgentToolName, spawn: next}, ctx, `{"agent_ids":["`+spawned.AgentID+`"],"max_wait":0}`)
	if len(out.Media) != 1 || out.Media[0].Path() != child.path {
		t.Fatalf("restarted media=%+v", out.Media)
	}
	pending, err := PendingAgentEvents(ctx, store, "parent")
	if err != nil || len(pending) != 0 {
		t.Fatalf("collected completion still pending: %+v %v", pending, err)
	}
}

type mediaPersistentRunner struct {
	*mediaRunner
	store session.AgentRunStore
}

func (r *mediaPersistentRunner) AgentRunStore() session.AgentRunStore { return r.store }

func TestPendingAgentEventsRecoverSameProcessReloadWithoutResumingChild(t *testing.T) {
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "session.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	record := session.AgentRun{ID: "reloaded-child", ParentSessionID: "parent", AgentName: "developer", Status: "running", NotifyOrigin: QueueAgentOriginWeb, OwnerInstanceID: agentrun.CurrentOwner(), UpdatedAt: time.Now()}
	if err := store.PutAgentRun(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	pending, err := PendingAgentEvents(context.Background(), store, "parent")
	if err != nil || len(pending) != 1 || pending[0].Status != "interrupted" {
		t.Fatalf("reloaded events = %+v, %v", pending, err)
	}
	stored, err := store.GetAgentRun(context.Background(), record.ID)
	if err != nil || stored.Status != "running" {
		t.Fatalf("child was auto-resumed: %+v, %v", stored, err)
	}
}

// An unsupported or mismatched host ignores notify_when_done instead of
// refusing the spawn; only a detached, still-running child gets a wait_agent
// notice. Web and terminal chat accept the trusted interactive origin.
func TestAgentNotifyIgnoredOnUntrustedHost(t *testing.T) {
	for _, tc := range []struct {
		name     string
		origin   QueueAgentOriginContext
		accepted bool
		inline   bool
	}{
		{"none", QueueAgentOriginContext{}, false, false},
		{"tui", QueueAgentOriginContext{Origin: QueueAgentOriginTUI, SessionID: "parent"}, true, false},
		{"tui inline", QueueAgentOriginContext{Origin: QueueAgentOriginTUI, SessionID: "parent"}, true, true},
		{"web", QueueAgentOriginContext{Origin: QueueAgentOriginWeb, SessionID: "parent"}, true, false},
		{"nested tui runner", QueueAgentOriginContext{Origin: QueueAgentOriginTUI, SessionID: "root-parent"}, false, false},
		{"other web session", QueueAgentOriginContext{Origin: QueueAgentOriginWeb, SessionID: "other"}, false, false},
		{"telegram", QueueAgentOriginContext{Origin: QueueAgentOriginTelegram, SessionID: "parent"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "session.db")})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			child := &lifecycleRunner{entered: make(chan string, 1), release: make(chan struct{})}
			tool := NewSpawnAgentTool(SpawnConfig{MaxParallel: 1, MaxDepth: 2}, 0)
			tool.SetRunner(&persistentLifecycleRunner{lifecycleRunner: child, store: store})
			ctx := ContextWithQueueAgentOrigin(core.ContextWithSessionID(context.Background(), "parent"), tc.origin)
			ctx = ContextWithAgentCompletionWake(ctx, func(string) {})
			args := `{"agent_name":"developer","prompt":"work","notify_when_done":true,"wait":0}`
			if tc.inline {
				close(child.release)
				args = `{"agent_name":"developer","prompt":"work","notify_when_done":true,"wait":60}`
			}
			out := lifecycleCall(t, tool, ctx, args)
			result := lifecycleResult(t, out)
			if out.IsError || result.AgentID == "" {
				t.Fatalf("output=%+v", out)
			}
			if tc.accepted {
				if strings.Contains(result.Notice, "notify_when_done was ignored") || (result.WakePolicy != "eager" && !tc.inline) {
					t.Fatalf("accepted notify receipt = %+v", result)
				}
			} else if !tc.inline && !strings.Contains(result.Notice, "wait_agent") {
				t.Fatalf("ignored notify missing wait_agent notice: %+v", result)
			} else if tc.inline && strings.Contains(result.Notice, "notify_when_done was ignored") {
				t.Fatalf("inline child got detached ignore notice: %+v", result)
			}
			<-child.entered
			if !tc.inline {
				close(child.release)
			}
			waitCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			if err := tool.Drain(waitCtx); err != nil {
				t.Fatal(err)
			}
			stored, err := store.GetAgentRun(context.Background(), result.AgentID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.accepted {
				if !stored.NotifyWhenDone || stored.NotifyOrigin != tc.origin.Origin {
					t.Fatalf("accepted stored run = %+v", stored)
				}
			} else if stored.NotifyWhenDone || stored.NotifyOrigin != "" {
				t.Fatalf("ignored stored run = %+v", stored)
			}
		})
	}
}

func TestHostLifecycleNoticeCannotResumeChild(t *testing.T) {
	tool := NewSpawnAgentTool(SpawnConfig{MaxParallel: 1, MaxDepth: 2}, 0)
	tool.SetRunner(&lifecycleRunner{})
	ctx := core.ContextWithSessionID(context.Background(), "parent")
	ctx = ContextWithAgentRecoveryNotice(ctx)
	out := lifecycleCall(t, &agentControlTool{name: ContinueAgentToolName, spawn: tool}, ctx, `{"agent_id":"interrupted-child"}`)
	if !out.IsError || !strings.Contains(out.Content, "explicit user confirmation") {
		t.Fatalf("host notice could auto-resume: %+v", out)
	}
}
