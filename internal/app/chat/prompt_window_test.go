package chat

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appmemory "github.com/term-llm/term-llm/internal/app/memory"
	"github.com/term-llm/term-llm/internal/app/runtime/approval"
	"github.com/term-llm/term-llm/internal/app/runtime/bootstrap"
	appserve "github.com/term-llm/term-llm/internal/app/serve"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/modelpolicy"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/skills"
	"github.com/term-llm/term-llm/internal/tools"
	"github.com/term-llm/term-llm/internal/tui/chat"
)

func setupChatPromptWindowEnv(t *testing.T) (cfgDir, workspace, dbPath string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	workspace = t.TempDir()
	t.Chdir(workspace)

	cfgDir = filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "term-llm")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(`default_provider: debug
providers:
  debug:
    model: fast
sessions:
  enabled: true
skills:
  enabled: true
chat:
  terminal_title: off
`), 0o600); err != nil {
		t.Fatal(err)
	}
	dbPath = filepath.Join(t.TempDir(), "sessions.db")
	return cfgDir, workspace, dbPath
}

func newTestChatInvocation(dbPath, memDBPath string) *chatInvocation {
	r := testInvocation()
	r.deps.SessionStore.DBPath = dbPath
	r.deps.MemoryPaths.DBPath = memDBPath
	r.deps.LoadConfig = bootstrap.LoadConfigWithSetup
	r.deps.CreateDebugLogger = bootstrap.CreateDebugLogger
	r.deps.StdoutIsTerminal = func() bool { return false }
	r.deps.ResolveApproval = func(cfg *config.Config, persisted *session.SessionApprovalMode, carried *tools.ApprovalMode, _ string) (approval.ResolvedMode, error) {
		return approval.Resolve(approval.ResolutionInput{Surface: approval.SurfaceChat, Config: cfg, Session: persisted, CLI: carried})
	}
	return r
}

func TestChatPromptWindowColdResumeBrokenIncludeLiveRevocationAndReload(t *testing.T) {
	ctx := context.Background()
	cfgDir, _, dbPath := setupChatPromptWindowEnv(t)
	memDBPath := filepath.Join(t.TempDir(), "memory.db")

	agentDir := filepath.Join(cfgDir, "agents", "writer")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	includePath := filepath.Join(agentDir, "snippet.md")
	if err := os.WriteFile(includePath, []byte("INCLUDE_V1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte(`name: writer
provider: debug
tools:
  enabled:
    - read_file
    - grep
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "system.md"), []byte("BASE_V1 {{file:snippet.md}}"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Fresh chat launch pins initial prompt.
	var sessID, initialPrompt string
	{
		restore := appserve.SwapProcessSessionInputs(appserve.NewSessionInputCoordinator())
		r := newTestChatInvocation(dbPath, memDBPath)
		rt, err := r.buildChatSessionRuntime(ctx, chatSessionLaunch{cliAgent: "writer"}, nil)
		if err != nil {
			restore()
			t.Fatalf("initial buildChatSessionRuntime: %v", err)
		}
		sessID = rt.model.SessionID()
		pwStore, ok := session.AsPromptWindowStore(rt.store)
		if !ok {
			rt.cleanupResources()
			restore()
			t.Fatal("expected prompt window store")
		}
		snap, err := pwStore.LoadPromptWindow(ctx, sessID)
		if err != nil {
			rt.cleanupResources()
			restore()
			t.Fatalf("LoadPromptWindow: %v", err)
		}
		if snap.State != session.PromptWindowPinned || !strings.Contains(snap.Prompt, "BASE_V1 INCLUDE_V1") {
			rt.cleanupResources()
			restore()
			t.Fatalf("initial snap = %+v", snap)
		}
		initialPrompt = snap.Prompt
		psStore, ok := rt.store.(session.ProviderStateStore)
		if !ok {
			rt.cleanupResources()
			restore()
			t.Fatal("expected ProviderStateStore")
		}
		if err := psStore.SaveProviderState(ctx, sessID, "debug", []byte(`{"cache":"kept"}`)); err != nil {
			rt.cleanupResources()
			restore()
			t.Fatalf("SaveProviderState: %v", err)
		}
		rt.cleanupResources()
		restore()
	}

	// 2. Edit agent prompt to contain a broken cyclic include (which would fail
	// if expansion ran on resume) and add a new skill, WITHOUT changing tools.
	cycleA := filepath.Join(agentDir, "cycle_a.md")
	cycleB := filepath.Join(agentDir, "cycle_b.md")
	if err := os.WriteFile(cycleA, []byte("{{file:cycle_b.md}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cycleB, []byte("{{file:cycle_a.md}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "system.md"), []byte("BASE_V2 {{file:cycle_a.md}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(includePath); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(cfgDir, "skills", "extra-skill")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: extra-skill\ndescription: Added after pin\n---\nExtra body.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3a. No-op cold resume (including generic SIGUSR2 restart with
	// refreshPrompt=false) must keep exact frozen bytes, skip broken cyclic
	// include expansion, never re-decorate with the new skill, and preserve
	// provider state.
	{
		restore := appserve.SwapProcessSessionInputs(appserve.NewSessionInputCoordinator())
		r := newTestChatInvocation(dbPath, memDBPath)
		rt, err := r.buildChatSessionRuntime(ctx, chatSessionLaunch{
			resumeRequested: true,
			resumeID:        sessID,
			refreshPrompt:   false,
		}, nil)
		if err != nil {
			restore()
			t.Fatalf("cold resume buildChatSessionRuntime: %v", err)
		}
		pwStore, _ := session.AsPromptWindowStore(rt.store)
		snap, err := pwStore.LoadPromptWindow(ctx, sessID)
		if err != nil {
			rt.cleanupResources()
			restore()
			t.Fatalf("LoadPromptWindow after cold resume: %v", err)
		}
		if snap.Prompt != initialPrompt {
			rt.cleanupResources()
			restore()
			t.Fatalf("prompt drifted on cold resume:\ngot:  %q\nwant: %q", snap.Prompt, initialPrompt)
		}
		if strings.Contains(snap.Prompt, "extra-skill") {
			rt.cleanupResources()
			restore()
			t.Fatalf("frozen prompt was re-decorated with new skill: %q", snap.Prompt)
		}
		psStore, _ := rt.store.(session.ProviderStateStore)
		ps, err := psStore.LoadProviderState(ctx, sessID, "debug")
		if err != nil || string(ps) != `{"cache":"kept"}` {
			rt.cleanupResources()
			restore()
			t.Fatalf("provider state must survive no-op cold resume, got %q err=%v", string(ps), err)
		}
		rt.cleanupResources()
		restore()
	}

	// 3b. Revoke grep from agent.yaml while the broken cyclic include remains:
	// cold resume must still keep the frozen prompt AND enforce live tool
	// revocation immediately.
	if err := os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte(`name: writer
provider: debug
tools:
  enabled:
    - read_file
`), 0o600); err != nil {
		t.Fatal(err)
	}
	{
		restore := appserve.SwapProcessSessionInputs(appserve.NewSessionInputCoordinator())
		r := newTestChatInvocation(dbPath, memDBPath)
		rt, err := r.buildChatSessionRuntime(ctx, chatSessionLaunch{
			resumeRequested: true,
			resumeID:        sessID,
			refreshPrompt:   false,
		}, nil)
		if err != nil {
			restore()
			t.Fatalf("cold resume after tool revocation: %v", err)
		}
		pwStore, _ := session.AsPromptWindowStore(rt.store)
		snap, err := pwStore.LoadPromptWindow(ctx, sessID)
		if err != nil || snap.Prompt != initialPrompt {
			rt.cleanupResources()
			restore()
			t.Fatalf("prompt drifted after tool revocation: %+v err=%v", snap, err)
		}
		var names []string
		for _, spec := range rt.toolMgr.Registry.GetSpecs() {
			names = append(names, spec.Name)
		}
		if slices.Contains(names, tools.GrepToolName) {
			rt.cleanupResources()
			restore()
			t.Fatalf("revoked tool %q still registered on resume: %v", tools.GrepToolName, names)
		}
		if !slices.Contains(names, tools.ReadFileToolName) {
			rt.cleanupResources()
			restore()
			t.Fatalf("kept tool %q missing on resume: %v", tools.ReadFileToolName, names)
		}
		rt.cleanupResources()
		restore()
	}

	// 4. Restore the include with V2 content and perform an intentional idle
	// /reload (refreshPrompt=true): the prompt MUST re-render and re-pin.
	if err := os.WriteFile(includePath, []byte("INCLUDE_V2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "system.md"), []byte("BASE_V2 {{file:snippet.md}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	{
		restore := appserve.SwapProcessSessionInputs(appserve.NewSessionInputCoordinator())
		r := newTestChatInvocation(dbPath, memDBPath)
		rt, err := r.buildChatSessionRuntime(ctx, chatSessionLaunch{
			resumeRequested: true,
			resumeID:        sessID,
			refreshPrompt:   true,
		}, nil)
		if err != nil {
			restore()
			t.Fatalf("intentional reload buildChatSessionRuntime: %v", err)
		}
		pwStore, _ := session.AsPromptWindowStore(rt.store)
		snap, err := pwStore.LoadPromptWindow(ctx, sessID)
		if err != nil {
			rt.cleanupResources()
			restore()
			t.Fatalf("LoadPromptWindow after /reload: %v", err)
		}
		if !strings.Contains(snap.Prompt, "BASE_V2 INCLUDE_V2") {
			rt.cleanupResources()
			restore()
			t.Fatalf("expected re-rendered prompt after idle /reload, got %q", snap.Prompt)
		}
		rt.cleanupResources()
		restore()
	}
}

func TestChatPromptWindowExplicitEmptyAndWhitespaceOverridesPersist(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		system string
	}{
		{name: "empty", system: ""},
		{name: "whitespace", system: "  \t\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, dbPath := setupChatPromptWindowEnv(t)
			memDBPath := filepath.Join(t.TempDir(), "memory.db")

			var sessID string
			{
				restore := appserve.SwapProcessSessionInputs(appserve.NewSessionInputCoordinator())
				r := newTestChatInvocation(dbPath, memDBPath)
				r.opts.SystemMessage = tc.system
				r.opts.Changed.System = true
				rt, err := r.buildChatSessionRuntime(ctx, chatSessionLaunch{}, nil)
				if err != nil {
					restore()
					t.Fatalf("launch with explicit system=%q: %v", tc.system, err)
				}
				sessID = rt.model.SessionID()
				pwStore, _ := session.AsPromptWindowStore(rt.store)
				snap, err := pwStore.LoadPromptWindow(ctx, sessID)
				if err != nil {
					rt.cleanupResources()
					restore()
					t.Fatal(err)
				}
				if snap.State != session.PromptWindowPinned || snap.Prompt != tc.system {
					rt.cleanupResources()
					restore()
					t.Fatalf("initial snap = %+v, want pinned %q", snap, tc.system)
				}
				rt.cleanupResources()
				restore()
			}

			// Plain cold resume without --system-message must preserve exact bytes.
			{
				restore := appserve.SwapProcessSessionInputs(appserve.NewSessionInputCoordinator())
				r := newTestChatInvocation(dbPath, memDBPath)
				rt, err := r.buildChatSessionRuntime(ctx, chatSessionLaunch{
					resumeRequested: true,
					resumeID:        sessID,
				}, nil)
				if err != nil {
					restore()
					t.Fatalf("plain cold resume: %v", err)
				}
				pwStore, _ := session.AsPromptWindowStore(rt.store)
				snap, err := pwStore.LoadPromptWindow(ctx, sessID)
				if err != nil {
					rt.cleanupResources()
					restore()
					t.Fatal(err)
				}
				if snap.State != session.PromptWindowPinned || snap.Prompt != tc.system {
					rt.cleanupResources()
					restore()
					t.Fatalf("resumed snap = %+v, want pinned %q", snap, tc.system)
				}
				rt.cleanupResources()
				restore()
			}
		})
	}
}

func TestChatCompactionPromptHookRerendersRetainsOnFailureAndRespectsOverride(t *testing.T) {
	ctx := context.Background()
	cfgDir, workspace, dbPath := setupChatPromptWindowEnv(t)
	agentDir := filepath.Join(cfgDir, "agents", "compactor")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	incPath := filepath.Join(agentDir, "inc.md")
	if err := os.WriteFile(incPath, []byte("INC_V2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte("name: compactor\nprovider: debug\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "system.md"), []byte("COMPACT_V2 {{file:inc.md}}"), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := session.NewStore(session.Config{Enabled: true, Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	t.Cleanup(appserve.SwapProcessSessionInputs(appserve.NewSessionInputCoordinator()))

	sess := &session.Session{
		ID:          session.NewID(),
		Provider:    "debug:fast",
		ProviderKey: "debug",
		Model:       "fast",
		Agent:       "compactor",
		CWD:         workspace,
		Mode:        session.ModeChat,
	}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	m0 := session.NewMessage(sess.ID, core.SystemText("OLD_PROMPT"), 0)
	m1 := session.NewMessage(sess.ID, core.UserText("hello"), 1)
	if err := store.AddMessage(ctx, sess.ID, m0); err != nil {
		t.Fatal(err)
	}
	if err := store.AddMessage(ctx, sess.ID, m1); err != nil {
		t.Fatal(err)
	}
	pwStore, _ := session.AsPromptWindowStore(store)
	binding := session.NormalizePromptWindowBinding("compactor", workspace)
	if _, err := pwStore.PinPromptWindow(ctx, sess.ID, "OLD_PROMPT", binding, true); err != nil {
		t.Fatal(err)
	}

	r := newTestChatInvocation(dbPath, filepath.Join(t.TempDir(), "memory.db"))
	cfg, err := bootstrap.LoadConfigWithSetup()
	if err != nil {
		t.Fatal(err)
	}
	var warnBuf bytes.Buffer
	hook, _ := newChatCompactionPromptHook(
		r,
		cfg,
		cfg.Chat.Instructions,
		func() (modelpolicy.Policy, runpkg.ParentModel) {
			return modelpolicy.Policy{}, runpkg.ParentModel{Provider: "debug", Model: "fast"}
		},
		nil,
		"compactor",
		appmemory.Paths{DBPath: filepath.Join(t.TempDir(), "memory.db")},
		"OLD_PROMPT",
		false,
		"",
		&warnBuf,
	)

	// 1. Successful compaction re-renders prompt, commits atomically, updates result.
	result := &engine.CompactionResult{
		NewMessages: []core.Message{core.SystemText("OLD_PROMPT"), core.UserText("summary")},
		Summary:     "summary",
	}
	full, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _, refreshed, nextPrompt, hasPrompt, err := hook(ctx, store, sess, full, result, false, "")
	if err != nil {
		t.Fatalf("hook compaction 1: %v", err)
	}
	if !hasPrompt || !strings.Contains(nextPrompt, "COMPACT_V2 INC_V2") {
		t.Fatalf("nextPrompt = %q (has=%v), want COMPACT_V2 INC_V2", nextPrompt, hasPrompt)
	}
	if result.NextSystemPrompt == nil || *result.NextSystemPrompt != nextPrompt {
		t.Fatalf("result.NextSystemPrompt = %v, want %q", result.NextSystemPrompt, nextPrompt)
	}
	if len(result.NewMessages) == 0 || result.NewMessages[0].Role != core.RoleSystem || len(result.NewMessages[0].Parts) == 0 || result.NewMessages[0].Parts[0].Text != nextPrompt {
		t.Fatalf("result.NewMessages[0] = %+v, want system %q", result.NewMessages, nextPrompt)
	}
	snap, err := pwStore.LoadPromptWindow(ctx, sess.ID)
	if err != nil || snap.Prompt != nextPrompt {
		t.Fatalf("durable snap = %+v err=%v, want %q", snap, err, nextPrompt)
	}

	// 2. Break include with a cycle -> compaction warns, retains previous prompt, still commits.
	if err := os.WriteFile(incPath, []byte("{{file:inc.md}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	warnBuf.Reset()
	full2, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	result2 := &engine.CompactionResult{
		NewMessages: []core.Message{core.SystemText(nextPrompt), core.UserText("summary-2")},
		Summary:     "summary-2",
	}
	_, _, refreshed2, nextPrompt2, hasPrompt2, err := hook(ctx, store, refreshed, full2, result2, false, "")
	if err != nil {
		t.Fatalf("hook compaction 2 (render error): %v", err)
	}
	if !hasPrompt2 || nextPrompt2 != nextPrompt {
		t.Fatalf("render error should retain previous prompt %q, got %q", nextPrompt, nextPrompt2)
	}
	if !strings.Contains(warnBuf.String(), "retaining previous prompt") {
		t.Fatalf("expected warning on render failure, got %q", warnBuf.String())
	}

	// 3. Explicit /system override (including whitespace-only) is respected verbatim.
	full3, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	result3 := &engine.CompactionResult{
		NewMessages: []core.Message{core.SystemText(nextPrompt2), core.UserText("summary-3")},
		Summary:     "summary-3",
	}
	_, _, _, nextPrompt3, hasPrompt3, err := hook(ctx, store, refreshed2, full3, result3, true, "   \n")
	if err != nil {
		t.Fatalf("hook compaction 3 (override): %v", err)
	}
	if !hasPrompt3 || nextPrompt3 != "   \n" {
		t.Fatalf("override prompt = %q (has=%v), want exact whitespace", nextPrompt3, hasPrompt3)
	}
	snap3, err := pwStore.LoadPromptWindow(ctx, sess.ID)
	if err != nil || snap3.Prompt != "   \n" {
		t.Fatalf("durable snap3 = %+v err=%v", snap3, err)
	}
}

func TestChatCompactionUsesLiveAdmittedSkillsAndFailsClosedOnConfigLoadError(t *testing.T) {
	ctx := context.Background()
	cfgDir, workspace, dbPath := setupChatPromptWindowEnv(t)

	// Create a preloaded skill declaring a script tool so unadmitted setup would
	// falsely claim "Declared script tools are not available in this prompt-only context".
	skillDir := filepath.Join(cfgDir, "skills", "scripted")
	if err := os.MkdirAll(filepath.Join(skillDir, "scripts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "scripts", "ping.sh"), []byte("#!/bin/sh\necho pong\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(`---
name: scripted
description: Skill with declared script tool
tools:
  - name: ping_tool
    description: Ping helper
    script: scripts/ping.sh
---
Use ping_tool to ping.
`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create a second skill in a worktree-like dir to simulate worktree replacement.
	worktreeDir := t.TempDir()
	wtSkillDir := filepath.Join(worktreeDir, ".skills", "wt-skill")
	if err := os.MkdirAll(wtSkillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtSkillDir, "SKILL.md"), []byte(`---
name: wt-skill
description: Worktree skill
---
Worktree body.
`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := bootstrap.LoadConfigWithSetup()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Skills.Enabled = true
	cfg.Skills.AutoInvoke = true
	cfg.Skills.MetadataBudgetTokens = 8000
	cfg.Skills.MaxVisibleSkills = 8

	// Admit the live skill setup against a real tool-capable engine + toolMgr.
	liveSetup := appserve.SetupSkillsInDir(&cfg.Skills, "scripted", "", io.Discard, workspace)
	if liveSetup == nil {
		t.Fatal("expected liveSetup")
	}
	eng := engine.NewEngine(mockprovider.NewMockProvider("mock").WithCapabilities(core.Capabilities{ToolCalls: true}), nil)
	toolMgr, err := tools.NewToolManager(&tools.ToolConfig{Enabled: []string{tools.ReadFileToolName}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { toolMgr.ApprovalMgr.Close() })
	appserve.RegisterSkillToolWithEngine(eng, toolMgr, liveSetup)

	// Simulate mutated launchCfg.Chat.Instructions (already assembled with metadata)
	// to prove load failure does NOT fall back to it or duplicate metadata.
	launchCfg := *cfg
	launchCfg.Chat.Instructions = "ALREADY_ASSEMBLED\n\n<available_skills>stale</available_skills>"

	store, err := session.NewStore(session.Config{Enabled: true, Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	t.Cleanup(appserve.SwapProcessSessionInputs(appserve.NewSessionInputCoordinator()))

	sess := &session.Session{
		ID:          session.NewID(),
		Provider:    "debug:fast",
		ProviderKey: "debug",
		Model:       "fast",
		CWD:         workspace,
		Mode:        session.ModeChat,
	}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	for i, msg := range []core.Message{core.SystemText("OLD_PROMPT"), core.UserText("hi")} {
		if err := store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, msg, i)); err != nil {
			t.Fatal(err)
		}
	}
	pwStore, _ := session.AsPromptWindowStore(store)
	binding := session.NormalizePromptWindowBinding("", workspace)
	if _, err := pwStore.PinPromptWindow(ctx, sess.ID, "OLD_PROMPT", binding, true); err != nil {
		t.Fatal(err)
	}

	currentSetup := liveSetup
	loadErr := error(nil)
	r := newTestChatInvocation(dbPath, filepath.Join(t.TempDir(), "memory.db"))
	r.opts.Skills = "scripted"
	r.deps.LoadConfig = func() (*config.Config, error) {
		if loadErr != nil {
			return nil, loadErr
		}
		fresh := *cfg
		fresh.Chat.Instructions = "DISK_INSTRUCTIONS"
		return &fresh, nil
	}

	var warnBuf bytes.Buffer
	hook, _ := newChatCompactionPromptHook(
		r,
		&launchCfg,
		"RAW_LAUNCH_INSTRUCTIONS",
		func() (modelpolicy.Policy, runpkg.ParentModel) {
			return modelpolicy.Policy{}, runpkg.ParentModel{Provider: "debug", Model: "fast"}
		},
		func() *skills.Setup { return currentSetup },
		"",
		appmemory.Paths{DBPath: filepath.Join(t.TempDir(), "memory.db")},
		"OLD_PROMPT",
		false,
		"",
		&warnBuf,
	)

	// 1. Live admitted preload must NOT claim declared script tools are unavailable.
	full1, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	res1 := &engine.CompactionResult{
		NewMessages: []core.Message{core.SystemText("OLD_PROMPT"), core.UserText("s1")},
		Summary:     "s1",
	}
	_, _, refreshed1, prompt1, has1, err := hook(ctx, store, sess, full1, res1, false, "")
	if err != nil {
		t.Fatalf("compaction 1: %v", err)
	}
	if !has1 || !strings.Contains(prompt1, "Use ping_tool to ping.") {
		t.Fatalf("expected admitted preload body in compacted prompt, got %q", prompt1)
	}
	if strings.Contains(prompt1, "not available in this prompt-only context") {
		t.Fatalf("compaction used unadmitted setup and falsely claimed tools unavailable:\n%s", prompt1)
	}

	// 2. Replace liveSkills (as worktree switch does) -> next compaction uses replacement.
	wtCfg := cfg.Skills
	wtCfg.IncludeProjectSkills = true
	replacement := appserve.SetupSkillsInDir(&wtCfg, "wt-skill", "", io.Discard, worktreeDir)
	appserve.RegisterSkillToolWithEngine(eng, toolMgr, replacement)
	currentSetup = replacement

	full2, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	res2 := &engine.CompactionResult{
		NewMessages: []core.Message{core.SystemText(prompt1), core.UserText("s2")},
		Summary:     "s2",
	}
	_, _, refreshed2, prompt2, _, err := hook(ctx, store, refreshed1, full2, res2, false, "")
	if err != nil {
		t.Fatalf("compaction 2: %v", err)
	}
	if !strings.Contains(prompt2, "Worktree body.") || strings.Contains(prompt2, "Use ping_tool to ping.") {
		t.Fatalf("expected replaced worktree skill setup, got %q", prompt2)
	}

	// 3. Config LoadConfig error must return error -> warn & retain prompt2, NEVER
	// re-render already-assembled launchCfg or duplicate metadata.
	loadErr = errors.New("config parse failed")
	warnBuf.Reset()
	full3, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	res3 := &engine.CompactionResult{
		NewMessages: []core.Message{core.SystemText(prompt2), core.UserText("s3")},
		Summary:     "s3",
	}
	_, _, _, prompt3, _, err := hook(ctx, store, refreshed2, full3, res3, false, "")
	if err != nil {
		t.Fatalf("compaction 3: %v", err)
	}
	if prompt3 != prompt2 {
		t.Fatalf("LoadConfig failure did not retain previous prompt:\ngot:  %q\nwant: %q", prompt3, prompt2)
	}
	if strings.Contains(prompt3, "ALREADY_ASSEMBLED") {
		t.Fatalf("LoadConfig failure fell back to already-assembled launchCfg: %q", prompt3)
	}
	if !strings.Contains(warnBuf.String(), "retaining previous prompt") {
		t.Fatalf("expected warning on LoadConfig failure, got %q", warnBuf.String())
	}
}

func TestChatNewAndClearFreshPromptBothPathsAndSwitchClearsSystemMessage(t *testing.T) {
	ctx := context.Background()
	cfgDir, _, dbPath := setupChatPromptWindowEnv(t)
	memDBPath := filepath.Join(t.TempDir(), "memory.db")

	agentDir := filepath.Join(cfgDir, "agents", "writer")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte("name: writer\nprovider: debug\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "system.md"), []byte("DISK_PROMPT_A"), 0o600); err != nil {
		t.Fatal(err)
	}

	restore := appserve.SwapProcessSessionInputs(appserve.NewSessionInputCoordinator())
	t.Cleanup(restore)

	// Start initial session A with explicit --system-message="CLI_INITIAL_A".
	r := newTestChatInvocation(dbPath, memDBPath)
	r.opts.SystemMessage = "CLI_INITIAL_A"
	r.opts.Changed.System = true
	rtA, err := r.buildChatSessionRuntime(ctx, chatSessionLaunch{cliAgent: "writer"}, nil)
	if err != nil {
		t.Fatalf("initial buildChatSessionRuntime: %v", err)
	}
	t.Cleanup(rtA.cleanupResources)
	sessIDA := rtA.model.SessionID()
	pwStoreA, _ := session.AsPromptWindowStore(rtA.store)
	if snap, err := pwStoreA.LoadPromptWindow(ctx, sessIDA); err != nil || snap.Prompt != "CLI_INITIAL_A" {
		t.Fatalf("initial snap A = %+v err=%v", snap, err)
	}

	// Edit disk agent prompt to DISK_PROMPT_B while session A is frozen.
	if err := os.WriteFile(filepath.Join(agentDir, "system.md"), []byte("DISK_PROMPT_B"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Path 1: Fallback /new and /clear (sessionSwitcher == nil) using the real
	// resolver installed by buildChatSessionRuntime must resolve DISK_PROMPT_B,
	// durably pin B, and NEVER adopt frozen A or stale CLI_INITIAL_A.
	for _, cmd := range []string{"/new", "/clear"} {
		_, _ = rtA.model.ExecuteCommand(cmd)
		newID := rtA.model.SessionID()
		if newID == sessIDA {
			t.Fatalf("%s did not create a new session", cmd)
		}
		snap, err := pwStoreA.LoadPromptWindow(ctx, newID)
		if err != nil || snap.State != session.PromptWindowPinned || !strings.Contains(snap.Prompt, "DISK_PROMPT_B") {
			t.Fatalf("fallback %s durable pin = %+v err=%v, want DISK_PROMPT_B", cmd, snap, err)
		}
		if strings.Contains(snap.Prompt, "CLI_INITIAL_A") || strings.Contains(snap.Prompt, "DISK_PROMPT_A") {
			t.Fatalf("fallback %s adopted stale prompt: %q", cmd, snap.Prompt)
		}
		sessIDA = newID
	}

	// Path 2: Real sessionSwitcher path (mirrors once.go clearing BOTH
	// Changed.System and SystemMessage before buildChatSessionRuntime).
	r.opts.SystemMessage = "CLI_STALE_VALUE"
	r.opts.Changed.System = true
	if err := os.WriteFile(filepath.Join(agentDir, "system.md"), []byte("DISK_PROMPT_C"), 0o600); err != nil {
		t.Fatal(err)
	}
	freshSess := &session.Session{
		ID:          session.NewID(),
		Provider:    "debug:fast",
		ProviderKey: "debug",
		Model:       "fast",
		Mode:        session.ModeChat,
		Origin:      session.OriginTUI,
		Agent:       "writer",
	}
	if err := rtA.store.Create(ctx, freshSess); err != nil {
		t.Fatal(err)
	}
	// Mirror once.go switcher clearing both Changed.System and SystemMessage.
	r.opts.Changed.MCP = false
	r.opts.Changed.System = false
	r.opts.SystemMessage = ""
	rtC, err := r.buildChatSessionRuntime(ctx, chatSessionLaunch{
		cliAgent:        "writer",
		resumeRequested: true,
		resumeID:        freshSess.ID,
	}, nil)
	if err != nil {
		t.Fatalf("switched buildChatSessionRuntime: %v", err)
	}
	t.Cleanup(rtC.cleanupResources)
	pwStoreC, _ := session.AsPromptWindowStore(rtC.store)
	snapC, err := pwStoreC.LoadPromptWindow(ctx, freshSess.ID)
	if err != nil || snapC.State != session.PromptWindowPinned || !strings.Contains(snapC.Prompt, "DISK_PROMPT_C") {
		t.Fatalf("switcher fresh session pin = %+v err=%v, want DISK_PROMPT_C", snapC, err)
	}
	if strings.Contains(snapC.Prompt, "CLI_STALE_VALUE") {
		t.Fatalf("switcher carried stale SystemMessage: %q", snapC.Prompt)
	}
}

func TestChatSIGUSR2ReloadClearsCLISystemMessageAndKeepsFrozenPrompt(t *testing.T) {
	ctx := context.Background()
	_, workspace, dbPath := setupChatPromptWindowEnv(t)
	memDBPath := filepath.Join(t.TempDir(), "memory.db")

	store, err := session.NewStore(session.Config{Enabled: true, Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	sess := &session.Session{
		ID:          session.NewID(),
		Provider:    "debug:fast",
		ProviderKey: "debug",
		Model:       "fast",
		CWD:         workspace,
		Mode:        session.ModeChat,
	}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	pwStore, _ := session.AsPromptWindowStore(store)
	if _, err := pwStore.PinPromptWindow(ctx, sess.ID, "FROZEN_BEFORE_SIGUSR2", session.NormalizePromptWindowBinding("", sess.CWD), true); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()

	t.Cleanup(appserve.SwapProcessSessionInputs(appserve.NewSessionInputCoordinator()))
	r := newTestChatInvocation(dbPath, memDBPath)
	// Simulate process re-execed with original --system-message on os.Args,
	// restoring a generic SIGUSR2 ReloadState (RefreshPrompt == false).
	r.opts.SystemMessage = "STALE_CLI_ARG"
	r.opts.Changed.System = true
	r.opts.AutoSend = []string{"unused"}
	r.deps.Interactive = func() bool { return false }
	r.deps.RestoreReloadState = func(_ string, dst any) (bool, error) {
		state := dst.(*chat.ReloadState)
		*state = chat.ReloadState{
			SessionID:     sess.ID,
			Provider:      "debug",
			Model:         "fast",
			RefreshPrompt: false,
		}
		return true, nil
	}
	stopErr := errors.New("stop after reload restore")
	r.deps.LoadConfig = func() (*config.Config, error) { return nil, stopErr }

	if err := r.run(ctx, nil); !errors.Is(err, stopErr) {
		t.Fatalf("run err = %v, want %v", err, stopErr)
	}
	if r.opts.Changed.System || r.opts.SystemMessage != "" {
		t.Fatalf("SIGUSR2 restore did not clear CLI SystemMessage: changed=%v value=%q", r.opts.Changed.System, r.opts.SystemMessage)
	}
	// Now build the resumed runtime with the cleared opts and confirm frozen prompt survives.
	r.deps.LoadConfig = bootstrap.LoadConfigWithSetup
	rt, err := r.buildChatSessionRuntime(ctx, chatSessionLaunch{
		resumeRequested: true,
		resumeID:        sess.ID,
		refreshPrompt:   false,
	}, nil)
	if err != nil {
		t.Fatalf("resumed runtime after SIGUSR2: %v", err)
	}
	t.Cleanup(rt.cleanupResources)
	pwResumed, _ := session.AsPromptWindowStore(rt.store)
	snap, err := pwResumed.LoadPromptWindow(ctx, sess.ID)
	if err != nil || snap.Prompt != "FROZEN_BEFORE_SIGUSR2" {
		t.Fatalf("SIGUSR2 overwrote frozen prompt: %+v err=%v", snap, err)
	}
}

type countingPromptWindowStore struct {
	session.Store
	pinCalls int
}

func (s *countingPromptWindowStore) UnwrapStore() session.Store { return s.Store }

func (s *countingPromptWindowStore) LoadPromptWindow(ctx context.Context, sessionID string) (session.PromptWindow, error) {
	pw, _ := session.AsPromptWindowStore(s.Store)
	return pw.LoadPromptWindow(ctx, sessionID)
}

func (s *countingPromptWindowStore) ResolveOrSeedPromptWindow(ctx context.Context, sessionID string, binding session.PromptWindowBinding) (session.PromptWindow, bool, error) {
	pw, _ := session.AsPromptWindowStore(s.Store)
	return pw.ResolveOrSeedPromptWindow(ctx, sessionID, binding)
}

func (s *countingPromptWindowStore) PinPromptWindow(ctx context.Context, sessionID, prompt string, binding session.PromptWindowBinding, force bool) (session.PromptWindow, error) {
	s.pinCalls++
	pw, _ := session.AsPromptWindowStore(s.Store)
	return pw.PinPromptWindow(ctx, sessionID, prompt, binding, force)
}

func (s *countingPromptWindowStore) InvalidatePromptWindow(ctx context.Context, sessionID string) error {
	pw, _ := session.AsPromptWindowStore(s.Store)
	return pw.InvalidatePromptWindow(ctx, sessionID)
}

func (s *countingPromptWindowStore) RefreshSessionInputs(ctx context.Context, id, prompt, tools string, equalTools func(string, string) bool, opts ...session.SessionInputRefreshOption) (session.SessionInputRefreshResult, error) {
	ref, _ := session.AsSessionInputRefresher(s.Store)
	return ref.RefreshSessionInputs(ctx, id, prompt, tools, equalTools, opts...)
}

func TestInstallChatSessionInputsObserverSkipsInitialForcedWriteOnPreparedResume(t *testing.T) {
	ctx := context.Background()
	_, _, dbPath := setupChatPromptWindowEnv(t)
	rawStore, err := session.NewStore(session.Config{Enabled: true, Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawStore.Close() })
	t.Cleanup(appserve.SwapProcessSessionInputs(appserve.NewSessionInputCoordinator()))

	counting := &countingPromptWindowStore{Store: rawStore}

	sess := &session.Session{
		ID:          session.NewID(),
		Provider:    "debug:fast",
		ProviderKey: "debug",
		Model:       "fast",
		Mode:        session.ModeChat,
	}
	if err := rawStore.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.Chat.Instructions = "EXISTING_PIN"
	eng := engine.NewEngine(mockprovider.NewMockProvider("mock"), nil)

	// 1. Existing already-prepared resume: registration must NOT force a SQLite PinPromptWindow write,
	// while a subsequent explicit /system mutation MUST write.
	mResumed := chat.New(cfg, mockprovider.NewMockProvider("mock"), eng, "debug", "fast", nil, 10, false, false, false, nil, "", "", false, "", counting, sess, false, nil, false, false, "", "", false)
	var updatedPrompt string
	installChatSessionInputsObserver(mResumed, counting, true, func(p string) { updatedPrompt = p })
	if counting.pinCalls != 0 {
		t.Fatalf("already-prepared resume triggered %d forced PinPromptWindow writes on observer setup, want 0", counting.pinCalls)
	}
	if updatedPrompt != "EXISTING_PIN" {
		t.Fatalf("observer did not sync initial compaction prompt: %q", updatedPrompt)
	}
	_, _ = mResumed.ExecuteCommand("/system AFTER_RESUME_OVERRIDE")
	if counting.pinCalls != 1 {
		t.Fatalf("subsequent /system triggered %d PinPromptWindow writes, want 1", counting.pinCalls)
	}

	// 2. Fresh session (alreadyPrepared == false): first registration MUST pin durably.
	counting.pinCalls = 0
	sessFresh := &session.Session{
		ID:          session.NewID(),
		Provider:    "debug:fast",
		ProviderKey: "debug",
		Model:       "fast",
		Mode:        session.ModeChat,
	}
	if err := rawStore.Create(ctx, sessFresh); err != nil {
		t.Fatal(err)
	}
	cfgFresh := &config.Config{}
	cfgFresh.Chat.Instructions = "FRESH_PIN"
	mFresh := chat.New(cfgFresh, mockprovider.NewMockProvider("mock"), eng, "debug", "fast", nil, 10, false, false, false, nil, "", "", false, "", counting, sessFresh, false, nil, false, false, "", "", false)
	installChatSessionInputsObserver(mFresh, counting, false, func(string) {})
	if counting.pinCalls != 1 {
		t.Fatalf("fresh session initial observer setup triggered %d PinPromptWindow writes, want 1", counting.pinCalls)
	}
}
