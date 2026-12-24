package chat

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
)

func TestReloadInspectRefreshPromptDistinguishesExplicitIdleReloadFromSIGUSR2(t *testing.T) {
	inspect := func(m *Model) ReloadState {
		t.Helper()
		reply := make(chan ReloadInspection, 1)
		m.inspectReload(ReloadInspectMsg{Context: context.Background(), Reply: reply})
		got := <-reply
		if got.Err != nil {
			t.Fatalf("inspectReload err = %v", got.Err)
		}
		return got.State
	}

	// 1. Generic external SIGUSR2 (cmdReload not invoked) keeps prompt frozen.
	m := newTestChatModel(false)
	m.EnableProcessReload()
	if state := inspect(m); state.RefreshPrompt {
		t.Fatal("generic SIGUSR2 must leave RefreshPrompt=false")
	}

	// 2. Explicit idle /reload sets RefreshPrompt=true.
	m2 := newTestChatModel(false)
	m2.EnableProcessReload()
	m2.explicitReloadRequested = true
	if state := inspect(m2); !state.RefreshPrompt {
		t.Fatal("explicit idle /reload must set RefreshPrompt=true")
	}

	// 3. Mid-turn continuation reload must NOT refresh the prompt even if
	// explicitReloadRequested was set.
	m3 := newTestChatModel(false)
	m3.EnableProcessReload()
	m3.explicitReloadRequested = true
	m3.suspendForReload(&core.Continuation{Turn: 1})
	if state := inspect(m3); state.RefreshPrompt {
		t.Fatal("mid-turn continuation reload must leave RefreshPrompt=false")
	}
}

func TestModelSwapKeepsFrozenSystemPromptWindow(t *testing.T) {
	m := newTestChatModel(false)
	m.config.Providers = map[string]config.ProviderConfig{
		"debug": {Model: "fast"},
	}
	m.providerKey = "debug"
	m.modelName = "fast"
	m.config.Chat.Instructions = "FROZEN_ORIGINAL_PROMPT"
	m.currentAgent = &agents.Agent{Name: "writer"}
	resolverCalls := 0
	m.SetRuntimeSystemContextResolver(func(targetAgent *agents.Agent, providerKey, modelName, dir string) (RuntimeSystemContext, error) {
		resolverCalls++
		return RuntimeSystemContext{
			SystemPrompt: "RECOMPUTED_FOR_" + modelName,
		}, nil
	}, RuntimeSystemContext{
		SystemPrompt: "FROZEN_ORIGINAL_PROMPT",
	})

	// Real model swap via /model must NOT re-resolve or mutate frozen instructions.
	m.cmdModel([]string{"debug:slow"})
	if m.modelName != "slow" {
		t.Fatalf("modelName = %q, want slow", m.modelName)
	}
	if resolverCalls != 0 {
		t.Fatalf("model swap invoked runtime system context resolver %d times", resolverCalls)
	}
	if m.config.Chat.Instructions != "FROZEN_ORIGINAL_PROMPT" {
		t.Fatalf("instructions changed on model swap: %q", m.config.Chat.Instructions)
	}

	// Verify /system updates instructions, marks override, and notifies observer.
	var observedPrompt string
	m.SetSessionInputsObserver(func(_ *session.Session, prompt, _ string) {
		observedPrompt = prompt
	})
	m.cmdSystem([]string{"CUSTOM", "OVERRIDE"})
	if !m.systemPromptOverridden || m.systemPromptOverride != "CUSTOM OVERRIDE" {
		t.Fatalf("override state = (%v, %q)", m.systemPromptOverridden, m.systemPromptOverride)
	}
	if m.config.Chat.Instructions != "CUSTOM OVERRIDE" || observedPrompt != "CUSTOM OVERRIDE" {
		t.Fatalf("instructions=%q observed=%q", m.config.Chat.Instructions, observedPrompt)
	}
}

func TestHandleCompactDoneHostVsNativeAndCancelledPromptWindow(t *testing.T) {
	ctx := context.Background()
	store, err := session.NewStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	m := newTestChatModel(true)
	m.store = store
	m.config.Chat.Instructions = "OLD_WINDOW_PROMPT"
	if err := store.Create(ctx, m.sess); err != nil {
		t.Fatal(err)
	}
	pwStore, ok := session.AsPromptWindowStore(store)
	if !ok {
		t.Fatal("expected prompt window store")
	}
	binding := session.NormalizePromptWindowBinding(m.sess.Agent, m.sess.CWD)
	if _, err := pwStore.PinPromptWindow(ctx, m.sess.ID, "OLD_WINDOW_PROMPT", binding, true); err != nil {
		t.Fatal(err)
	}

	hookCalls := 0
	m.SetCompactionPromptHook(func(ctx context.Context, st session.Store, sess *session.Session, full []session.Message, result *engine.CompactionResult, overridden bool, overridePrompt string) ([]session.Message, int, *session.Session, string, bool, error) {
		hookCalls++
		nextPrompt := "NEW_WINDOW_PROMPT"
		compactCtx := session.WithCompactionPromptWindow(ctx, st, nextPrompt, binding)
		updated, activeStart, refreshed, err := session.ApplyCompaction(compactCtx, st, sess, full, result)
		if err != nil {
			return updated, activeStart, refreshed, "", false, err
		}
		if result != nil {
			result.SetSystemPrompt(nextPrompt)
		}
		return updated, activeStart, refreshed, nextPrompt, true, nil
	})

	// 1. Native compaction must NOT invoke the host compaction hook or mutate
	// the pinned prompt window.
	m.handleCompactDone(compactDoneMsg{
		native: &core.NativeCompactResult{PreTokens: 1000, PostTokens: 200},
	})
	if hookCalls != 0 {
		t.Fatalf("native compaction invoked host hook %d times", hookCalls)
	}
	if m.config.Chat.Instructions != "OLD_WINDOW_PROMPT" {
		t.Fatalf("native compaction mutated instructions to %q", m.config.Chat.Instructions)
	}
	if snap, err := pwStore.LoadPromptWindow(ctx, m.sess.ID); err != nil || snap.Prompt != "OLD_WINDOW_PROMPT" {
		t.Fatalf("native compaction mutated durable prompt: %+v err=%v", snap, err)
	}

	// 2. Failed/cancelled compaction must NOT mutate the prompt window.
	m.handleCompactDone(compactDoneMsg{err: context.Canceled})
	m.handleCompactDone(compactDoneMsg{err: errors.New("summarizer failed")})
	if hookCalls != 0 {
		t.Fatalf("failed/cancelled compaction invoked host hook %d times", hookCalls)
	}
	if m.config.Chat.Instructions != "OLD_WINDOW_PROMPT" {
		t.Fatalf("failed compaction mutated instructions to %q", m.config.Chat.Instructions)
	}

	// 3. Successful host compaction updates both durable prompt and m.config.Chat.Instructions.
	m.messages = []session.Message{
		*session.NewMessage(m.sess.ID, core.SystemText("OLD_WINDOW_PROMPT"), 0),
		*session.NewMessage(m.sess.ID, core.UserText("hi"), 1),
	}
	for i := range m.messages {
		if err := store.AddMessage(ctx, m.sess.ID, &m.messages[i]); err != nil {
			t.Fatal(err)
		}
	}
	m.handleCompactDone(compactDoneMsg{
		result: &engine.CompactionResult{
			NewMessages: []core.Message{core.SystemText("OLD_WINDOW_PROMPT"), core.UserText("summary")},
			Summary:     "summary",
		},
	})
	if hookCalls != 1 {
		t.Fatalf("host compaction hook calls = %d, want 1", hookCalls)
	}
	if m.config.Chat.Instructions != "NEW_WINDOW_PROMPT" {
		t.Fatalf("instructions after host compaction = %q, want NEW_WINDOW_PROMPT", m.config.Chat.Instructions)
	}
	if snap, err := pwStore.LoadPromptWindow(ctx, m.sess.ID); err != nil || snap.Prompt != "NEW_WINDOW_PROMPT" {
		t.Fatalf("durable prompt after host compaction = %+v err=%v", snap, err)
	}
}

func TestFallbackNewAndClearResolveFreshPromptAndProjectIt(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		run  func(m *Model)
	}{
		{name: "cmdNew", run: func(m *Model) { m.cmdNew() }},
		{name: "cmdClear", run: func(m *Model) { m.cmdClear() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := session.NewStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()

			m := newTestChatModel(true)
			m.store = store
			m.config.Chat.Instructions = "FROZEN_A"
			m.systemPromptOverridden = true
			m.systemPromptOverride = "OVERRIDE_A"
			if err := store.Create(ctx, m.sess); err != nil {
				t.Fatal(err)
			}
			pwStore, _ := session.AsPromptWindowStore(store)
			if _, err := pwStore.PinPromptWindow(ctx, m.sess.ID, "FROZEN_A", session.NormalizePromptWindowBinding(m.sess.Agent, m.sess.CWD), true); err != nil {
				t.Fatal(err)
			}
			oldID := m.sess.ID

			var observed []string
			m.SetSessionInputsObserver(func(bound *session.Session, prompt, _ string) {
				observed = append(observed, bound.ID+":"+prompt)
				_, _ = pwStore.PinPromptWindow(ctx, bound.ID, prompt, session.NormalizePromptWindowBinding(bound.Agent, bound.CWD), true)
			})
			observed = nil // clear initial observer call

			// Resolver error must fail closed without creating a new session or adopting FROZEN_A.
			m.SetRuntimeSystemContextResolver(func(_ *agents.Agent, _, _, _ string) (RuntimeSystemContext, error) {
				return RuntimeSystemContext{}, errors.New("broken disk prompt")
			}, RuntimeSystemContext{SystemPrompt: "FROZEN_A", PromptFrozen: true})
			tc.run(m)
			if m.sess.ID != oldID {
				t.Fatalf("failed resolver switched session from %q to %q", oldID, m.sess.ID)
			}
			if len(observed) != 0 {
				t.Fatalf("failed resolver unexpectedly notified observer: %v", observed)
			}

			// Resolver returning disk B must pin B on the new session and project B.
			m.SetRuntimeSystemContextResolver(func(_ *agents.Agent, _, _, _ string) (RuntimeSystemContext, error) {
				return RuntimeSystemContext{SystemPrompt: "FRESH_DISK_B"}, nil
			}, RuntimeSystemContext{SystemPrompt: "FROZEN_A", PromptFrozen: true})
			tc.run(m)
			if m.sess.ID == oldID {
				t.Fatal("expected new session ID")
			}
			if m.config.Chat.Instructions != "FRESH_DISK_B" {
				t.Fatalf("instructions = %q, want FRESH_DISK_B", m.config.Chat.Instructions)
			}
			if m.systemPromptOverridden || m.systemPromptOverride != "" {
				t.Fatalf("override not cleared: (%v, %q)", m.systemPromptOverridden, m.systemPromptOverride)
			}
			if !m.runtimeSystemContext.PromptFrozen {
				t.Fatal("new session runtime context should be marked frozen")
			}
			if len(observed) != 1 || observed[0] != m.sess.ID+":FRESH_DISK_B" {
				t.Fatalf("observer calls = %v, want [%s:FRESH_DISK_B]", observed, m.sess.ID)
			}
			snap, err := pwStore.LoadPromptWindow(ctx, m.sess.ID)
			if err != nil || snap.State != session.PromptWindowPinned || snap.Prompt != "FRESH_DISK_B" {
				t.Fatalf("durable pin on new session = %+v err=%v", snap, err)
			}
			m.messages = []session.Message{*session.NewMessage(m.sess.ID, core.UserText("hi"), 0)}
			projected := m.buildMessagesForStream()
			if len(projected) == 0 || projected[0].Role != core.RoleSystem || core.MessageText(projected[0]) != "FRESH_DISK_B" {
				t.Fatalf("projected prompt = %+v, want FRESH_DISK_B", projected)
			}
		})
	}
}

func TestWorktreeSwitchOnlyRefreshesActiveLeadingSystemAndMarksFrozen(t *testing.T) {
	ctx := context.Background()
	store, err := session.NewStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	m := newTestChatModel(true)
	m.store = store
	m.sess.CWD = t.TempDir()
	if err := store.Create(ctx, m.sess); err != nil {
		t.Fatal(err)
	}

	archivedSys := session.NewMessage(m.sess.ID, core.SystemText("ARCHIVED_SYSTEM"), 0)
	archivedUser := session.NewMessage(m.sess.ID, core.UserText("old turn"), 1)
	activeSys := session.NewMessage(m.sess.ID, core.SystemText("ACTIVE_OLD"), 2)
	activeUser := session.NewMessage(m.sess.ID, core.UserText("new turn"), 3)
	for _, msg := range []*session.Message{archivedSys, archivedUser, activeSys, activeUser} {
		if err := store.AddMessage(ctx, m.sess.ID, msg); err != nil {
			t.Fatal(err)
		}
	}
	m.messages = []session.Message{*archivedSys, *archivedUser, *activeSys, *activeUser}
	m.compactionIdx = 2

	dirB := t.TempDir()
	m.SetRuntimeSystemContextResolver(func(_ *agents.Agent, _, _, dir string) (RuntimeSystemContext, error) {
		return RuntimeSystemContext{SystemPrompt: "WORKTREE_" + filepath.Base(dir)}, nil
	}, RuntimeSystemContext{SystemPrompt: "ACTIVE_OLD", PromptFrozen: true})

	if err := m.applyRuntimeDirectory(dirB, dirB); err != nil {
		t.Fatalf("applyRuntimeDirectory(dirB): %v", err)
	}
	wantB := "WORKTREE_" + filepath.Base(dirB)
	if !m.runtimeSystemContext.PromptFrozen {
		t.Fatal("worktree switch must mark new runtime context PromptFrozen=true")
	}
	if m.messages[0].TextContent != "ARCHIVED_SYSTEM" {
		t.Fatalf("archived system row mutated in memory: %q", m.messages[0].TextContent)
	}
	if m.messages[2].TextContent != wantB {
		t.Fatalf("active leading system row = %q, want %q", m.messages[2].TextContent, wantB)
	}
	persisted, err := store.GetMessages(ctx, m.sess.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if persisted[0].TextContent != "ARCHIVED_SYSTEM" || persisted[2].TextContent != wantB {
		t.Fatalf("persisted rows = (%q, %q), want (ARCHIVED_SYSTEM, %q)", persisted[0].TextContent, persisted[2].TextContent, wantB)
	}

	// When active window starts with a user row (no active leading system),
	// worktree switch must leave archived system row untouched.
	m.compactionIdx = 3
	dirC := t.TempDir()
	if err := m.applyRuntimeDirectory(dirC, dirC); err != nil {
		t.Fatalf("applyRuntimeDirectory(dirC): %v", err)
	}
	wantC := "WORKTREE_" + filepath.Base(dirC)
	if !m.runtimeSystemContext.PromptFrozen || m.config.Chat.Instructions != wantC {
		t.Fatalf("runtime context after dirC = (%v, %q), want (true, %q)", m.runtimeSystemContext.PromptFrozen, m.config.Chat.Instructions, wantC)
	}
	persisted, err = store.GetMessages(ctx, m.sess.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if persisted[0].TextContent != "ARCHIVED_SYSTEM" || persisted[2].TextContent != wantB {
		t.Fatalf("archived rows mutated when active window lacked system row: (%q, %q)", persisted[0].TextContent, persisted[2].TextContent)
	}
}
