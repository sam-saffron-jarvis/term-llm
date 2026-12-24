package serve

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil"
	"github.com/term-llm/term-llm/internal/tools"
)

func systemPromptFromMessages(msgs []core.Message) string {
	var text strings.Builder
	for _, msg := range msgs {
		if msg.Role == core.RoleSystem {
			text.WriteString(core.MessageText(msg))
		}
	}
	return text.String()
}

type serveRuntimePersistentToolProvider struct {
	serveRuntimePersistentProvider
}

func (p *serveRuntimePersistentToolProvider) Capabilities() core.Capabilities {
	return core.Capabilities{ManagesOwnContext: true, ToolCalls: true}
}

func TestWebPromptWindowColdRestartModelSwapAndDefaultFlag(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := context.Background()
	store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "sessions.db"))
	cfg := &config.Config{
		DefaultProvider: "mock",
		Providers:       map[string]config.ProviderConfig{"mock": {Model: "model-a"}},
	}

	makeServer := func(serverDefaultPrompt string, providers *[]*serveRuntimePersistentProvider) *serveServer {
		factory := func(ctx context.Context, request serveRuntimeRequest) (*serveRuntime, error) {
			provider := &serveRuntimePersistentProvider{}
			runner := newCmdRunner(cfg, cmdRunnerOptions{
				Store:              store,
				Inputs:             request.Inputs,
				RestoreSettings:    request.settings,
				RestoreAgentSkills: request.agentSkills,
				SystemMessage:      serverDefaultPrompt,
				SystemMessageSet:   serverDefaultPrompt != "",
			}).(*cmdRunner)
			env, err := runner.prepare(ctx, runpkg.Request{
				SessionID:        request.SessionID,
				Platform:         runpkg.PlatformWeb,
				Cwd:              request.RuntimeDir,
				AgentName:        request.Agent,
				DeferSession:     true,
				Provider:         request.Provider,
				Model:            request.Model,
				ProviderInstance: provider,
			}, nil)
			if err != nil {
				return nil, err
			}
			*providers = append(*providers, provider)
			return env.runtime, nil
		}
		srv := &serveServer{
			cfg:                 serveServerConfig{ui: true, basePath: "/chat"},
			cfgRef:              cfg,
			store:               store,
			agentRuntimeFactory: factory,
			runtimeFactory:      factory,
			sessionMgr: newServeSessionManager(time.Minute, 10, func(ctx context.Context) (*serveRuntime, error) {
				return factory(ctx, serveRuntimeRequest{})
			}),
		}
		t.Cleanup(srv.sessionMgr.Close)
		return srv
	}

	// 1. First server process: create agent and run turn 1 (no server default
	// prompt override so the agent's system.md + include is pinned).
	var providers1 []*serveRuntimePersistentProvider
	restore1 := SwapProcessSessionInputs(NewSessionInputCoordinator())
	srv1 := makeServer("", &providers1)
	fixture := func(text string) map[string]any { return map[string]any{"data": []byte(text)} }
	saveAgentRefreshFixture(t, srv1, "create", map[string]map[string]any{
		"agent.yaml":       fixture("name: Ada\nmodel: model-a\ntools:\n  enabled: [read_file]\n"),
		"system.md":        fixture("V1 {{file:prompts/voice.md}}"),
		"prompts/voice.md": fixture("VOICE_ONE"),
	})
	id := session.NewID()
	status, resp1 := doResponsesFirstParty(t, srv1, `{"input":"turn 1","client_message_id":"t1","agent":"ada"}`, id)
	if status != http.StatusOK {
		restore1()
		t.Fatalf("turn 1 status = %d body=%#v", status, resp1)
	}
	firstRespID := resp1["id"].(string)
	if len(providers1) == 0 || len(providers1[0].received) == 0 {
		restore1()
		t.Fatal("missing turn 1 prompt")
	}
	pinnedPrompt := systemPromptFromMessages(providers1[0].received[0])
	if !strings.Contains(pinnedPrompt, "V1 VOICE_ONE") {
		restore1()
		t.Fatalf("turn 1 prompt = %q, want V1 VOICE_ONE", pinnedPrompt)
	}
	// Seed an unrelated provider state key to verify cold restart no-op does not
	// wipe session_provider_state (while mock's own JSON state is imported by srv2).
	stateStore := store.(session.ProviderStateStore)
	if err := stateStore.SaveProviderState(ctx, id, "other-provider", []byte("state-v1")); err != nil {
		restore1()
		t.Fatal(err)
	}
	restore1()

	// 2. Break the agent prompt with a cyclic include on disk.
	agentDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "term-llm", "agents", "ada")
	if err := os.WriteFile(filepath.Join(agentDir, "prompts", "cycle_a.md"), []byte("{{file:cycle_b.md}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "prompts", "cycle_b.md"), []byte("{{file:cycle_a.md}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "system.md"), []byte("V2 {{file:prompts/cycle_a.md}}"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Simulate cold restart with a different server default flag AND model swap.
	var providers2 []*serveRuntimePersistentProvider
	t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
	srv2 := makeServer("SERVER-DEFAULT-B", &providers2)
	srv2.installAgentChoices([]string{"ada"})
	status, resp2 := doResponsesFirstParty(t, srv2, `{"input":"turn 2","client_message_id":"t2","previous_response_id":"`+firstRespID+`","agent":"ada","model":"mock:model-b"}`, id)
	if status != http.StatusOK {
		t.Fatalf("cold restart turn 2 status = %d body=%#v", status, resp2)
	}
	if len(providers2) == 0 || len(providers2[0].received) == 0 {
		t.Fatal("missing turn 2 prompt")
	}
	if providers2[0].importCalls != 1 {
		t.Fatalf("cold restart no-op did not import persisted continuation: importCalls=%d", providers2[0].importCalls)
	}
	rt2, ok := srv2.sessionMgr.Get(id)
	if !ok || rt2 == nil {
		t.Fatal("missing restarted runtime")
	}
	if rt2.systemPrompt != pinnedPrompt {
		t.Fatalf("cold restart drifted runtime prompt:\ngot:  %q\nwant: %q", rt2.systemPrompt, pinnedPrompt)
	}
	pwStore, _ := session.AsPromptWindowStore(store)
	if snap, err := pwStore.LoadPromptWindow(ctx, id); err != nil || snap.Prompt != pinnedPrompt {
		t.Fatalf("cold restart drifted durable prompt: %+v err=%v", snap, err)
	}
	if blob, err := stateStore.LoadProviderState(ctx, id, "other-provider"); err != nil || string(blob) != "state-v1" {
		t.Fatalf("cold restart no-op cleared provider state: %q err=%v", string(blob), err)
	}
}

func TestWebAgentPromptOnlyIncludeSaveSkipsRebuildWhileRuntimeSaveRebuilds(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
	store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "sessions.db"))
	cfg := &config.Config{
		DefaultProvider: "mock",
		Providers:       map[string]config.ProviderConfig{"mock": {Model: "default-model"}},
	}
	var providers []*serveRuntimePersistentToolProvider
	factory := func(ctx context.Context, request serveRuntimeRequest) (*serveRuntime, error) {
		provider := &serveRuntimePersistentToolProvider{}
		runner := newCmdRunner(cfg, cmdRunnerOptions{
			Store:              store,
			Inputs:             request.Inputs,
			RestoreSettings:    request.settings,
			RestoreAgentSkills: request.agentSkills,
		}).(*cmdRunner)
		env, err := runner.prepare(ctx, runpkg.Request{
			SessionID:        request.SessionID,
			Platform:         runpkg.PlatformWeb,
			Cwd:              request.RuntimeDir,
			AgentName:        request.Agent,
			DeferSession:     true,
			Provider:         request.Provider,
			Model:            request.Model,
			ProviderInstance: provider,
		}, nil)
		if err != nil {
			return nil, err
		}
		providers = append(providers, provider)
		return env.runtime, nil
	}
	srv := &serveServer{
		cfg:                 serveServerConfig{ui: true, basePath: "/chat"},
		cfgRef:              cfg,
		store:               store,
		agentRuntimeFactory: factory,
		runtimeFactory:      factory,
		sessionMgr: newServeSessionManager(time.Minute, 10, func(ctx context.Context) (*serveRuntime, error) {
			return factory(ctx, serveRuntimeRequest{})
		}),
	}
	t.Cleanup(srv.sessionMgr.Close)

	fixture := func(text string) map[string]any { return map[string]any{"data": []byte(text)} }
	saveAgentRefreshFixture(t, srv, "create", map[string]map[string]any{
		"agent.yaml":       fixture("name: Ada\ntools:\n  enabled: [read_file, grep]\n"),
		"system.md":        fixture("Header\n{{file:memory/recent.md}}\n"),
		"memory/recent.md": fixture("RECENT_V1"),
	})

	id := session.NewID()
	status1, resp1 := doResponsesFirstParty(t, srv, `{"input":"turn 1","client_message_id":"t1","agent":"ada"}`, id)
	if status1 != http.StatusOK {
		t.Fatalf("turn 1 status = %d body=%#v", status1, resp1)
	}
	id1 := resp1["id"].(string)
	if len(providers) != 1 || len(providers[0].received) != 1 {
		t.Fatalf("providers after turn 1 = %d, want 1", len(providers))
	}
	initialPrompt := systemPromptFromMessages(providers[0].received[0])

	// Save ONLY memory/recent.md (included by system.md via {{file:...}}):
	// must NOT rebuild runtime or reset continuation.
	saveAgentRefreshFixture(t, srv, "update", map[string]map[string]any{
		"memory/recent.md": fixture("RECENT_V2"),
	})
	status2, resp2 := doResponsesFirstParty(t, srv, `{"input":"turn 2","client_message_id":"t2","previous_response_id":"`+id1+`"}`, id)
	if status2 != http.StatusOK {
		t.Fatalf("turn 2 status = %d body=%#v", status2, resp2)
	}
	id2 := resp2["id"].(string)
	if len(providers) != 1 || len(providers[0].received) != 2 || providers[0].importCalls != 1 {
		t.Fatalf("prompt-only include edit rebuilt runtime or reset warm continuation: providers=%d received=%d imports=%d", len(providers), len(providers[0].received), providers[0].importCalls)
	}
	rt1, _ := srv.sessionMgr.Get(id)
	if rt1.systemPrompt != initialPrompt {
		t.Fatalf("prompt drifted after include edit: %q vs %q", rt1.systemPrompt, initialPrompt)
	}

	// Save agent.yaml revoking grep: MUST rebuild runtime and enforce live
	// revocation while keeping the window's frozen prompt.
	saveAgentRefreshFixture(t, srv, "update", map[string]map[string]any{
		"agent.yaml": fixture("name: Ada\ntools:\n  enabled: [read_file]\n"),
	})
	status3, resp3 := doResponsesFirstParty(t, srv, `{"input":"turn 3","client_message_id":"t3","previous_response_id":"`+id2+`"}`, id)
	if status3 != http.StatusOK {
		t.Fatalf("turn 3 status = %d body=%#v", status3, resp3)
	}
	if len(providers) != 2 {
		t.Fatalf("runtime-affecting agent.yaml edit did not rebuild runtime: providers=%d, want 2", len(providers))
	}
	if got := systemPromptFromMessages(providers[1].received[0]); got != initialPrompt {
		t.Fatalf("runtime-affecting edit drifted frozen prompt: %q vs %q", got, initialPrompt)
	}
	rt, ok := srv.sessionMgr.Get(id)
	if !ok || rt == nil {
		t.Fatal("missing live runtime after turn 3")
	}
	if _, hasGrep := rt.engine.Tools().Get(tools.GrepToolName); hasGrep {
		t.Fatal("revoked tool grep is still registered after agent.yaml save")
	}
	if _, hasRead := rt.engine.Tools().Get(tools.ReadFileToolName); !hasRead {
		t.Fatal("kept tool read_file missing after agent.yaml save")
	}
}

func TestWebWorktreeRebindInvalidatesAndNeverResurrectsAfterColdRestart(t *testing.T) {
	ctx := context.Background()
	store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "sessions.db"))
	cfg := &config.Config{
		DefaultProvider: "mock",
		Providers:       map[string]config.ProviderConfig{"mock": {Model: "mock-model"}},
	}
	dirA := t.TempDir()
	dirB := t.TempDir()

	sess := &session.Session{
		ID:          session.NewID(),
		Provider:    "mock",
		ProviderKey: "mock",
		Model:       "mock-model",
		Mode:        session.ModeChat,
		CWD:         dirA,
	}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if err := store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, core.SystemText("PROMPT_DIR_A"), 0)); err != nil {
		t.Fatal(err)
	}
	if err := store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, core.UserText("hello"), 1)); err != nil {
		t.Fatal(err)
	}
	pwStore, _ := session.AsPromptWindowStore(store)
	if _, err := pwStore.PinPromptWindow(ctx, sess.ID, "PROMPT_DIR_A", session.NormalizePromptWindowBinding("", dirA), true); err != nil {
		t.Fatal(err)
	}

	// Simulate worktree rebind to dirB: invalidate prompt window & update CWD.
	if err := pwStore.InvalidatePromptWindow(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	sess.CWD = dirB
	if err := store.Update(ctx, sess); err != nil {
		t.Fatal(err)
	}

	// Simulate cold restart (fresh coordinator + fresh serveServer).
	t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
	factory := func(ctx context.Context, request serveRuntimeRequest) (*serveRuntime, error) {
		runner := newCmdRunner(cfg, cmdRunnerOptions{
			Store:            store,
			Inputs:           request.Inputs,
			SystemMessage:    "PROMPT_FOR_" + request.RuntimeDir,
			SystemMessageSet: true,
		}).(*cmdRunner)
		env, err := runner.prepare(ctx, runpkg.Request{
			SessionID:        request.SessionID,
			Platform:         runpkg.PlatformWeb,
			Cwd:              request.RuntimeDir,
			DeferSession:     true,
			ProviderInstance: mockprovider.NewMockProvider("mock"),
		}, nil)
		if err != nil {
			return nil, err
		}
		return env.runtime, nil
	}
	srv := &serveServer{
		store:               store,
		cfgRef:              cfg,
		agentRuntimeFactory: factory,
		runtimeFactory:      factory,
		sessionMgr: newServeSessionManager(time.Minute, 10, func(ctx context.Context) (*serveRuntime, error) {
			return factory(ctx, serveRuntimeRequest{})
		}),
	}
	t.Cleanup(srv.sessionMgr.Close)

	rt, err := srv.prepareUIRuntime(ctx, serveRuntimeRequest{
		SessionID:     sess.ID,
		RuntimeDir:    dirB,
		RefreshInputs: true,
	}, serveWorkspaceBinding{RuntimeDir: dirB})
	if err != nil {
		t.Fatalf("prepareUIRuntime after worktree rebind: %v", err)
	}
	wantPrompt := "PROMPT_FOR_" + dirB
	if rt.systemPrompt != wantPrompt {
		t.Fatalf("resurrected stale prompt %q, want %q", rt.systemPrompt, wantPrompt)
	}
	snap, err := pwStore.LoadPromptWindow(ctx, sess.ID)
	if err != nil || snap.State != session.PromptWindowPinned || snap.Prompt != wantPrompt {
		t.Fatalf("durable snap = %+v err=%v, want pinned %q", snap, err, wantPrompt)
	}
}

func TestWebForkInheritsExactPinnedPromptAndUndoKeepsWindow(t *testing.T) {
	ctx := context.Background()
	store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "sessions.db"))
	pwStore, _ := session.AsPromptWindowStore(store)
	branchStore := store.(session.ConversationBranchStore)
	undoStore := store.(session.TranscriptUndoRedoStore)
	cfg := &config.Config{
		DefaultProvider: "mock",
		Providers:       map[string]config.ProviderConfig{"mock": {Model: "mock-model"}},
	}

	for _, tc := range []struct {
		name   string
		prompt string
	}{
		{name: "text", prompt: "FORK_PINNED_TEXT"},
		{name: "empty", prompt: ""},
		{name: "whitespace", prompt: "  \t\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			parent := &session.Session{
				ID:          session.NewID(),
				Provider:    "mock",
				ProviderKey: "mock",
				Model:       "mock-model",
				Mode:        session.ModeChat,
				CWD:         dir,
			}
			if err := store.Create(ctx, parent); err != nil {
				t.Fatal(err)
			}
			seq := 0
			if tc.prompt != "" {
				if err := store.AddMessage(ctx, parent.ID, session.NewMessage(parent.ID, core.SystemText(tc.prompt), seq)); err != nil {
					t.Fatal(err)
				}
				seq++
			}
			if err := store.AddMessage(ctx, parent.ID, session.NewMessage(parent.ID, core.UserText("u1"), seq)); err != nil {
				t.Fatal(err)
			}
			a1 := session.NewMessage(parent.ID, core.AssistantText("a1"), seq+1)
			if err := store.AddMessage(ctx, parent.ID, a1); err != nil {
				t.Fatal(err)
			}
			if _, err := pwStore.PinPromptWindow(ctx, parent.ID, tc.prompt, session.NormalizePromptWindowBinding("", dir), true); err != nil {
				t.Fatal(err)
			}

			// Fork inherits exact pinned prompt bytes.
			branch, err := branchStore.CreateBranch(ctx, parent.ID, session.CreateBranchOptions{
				AnchorMessageID: a1.ID,
				IdempotencyKey:  "fork-" + tc.name,
			})
			if err != nil {
				t.Fatalf("CreateBranch: %v", err)
			}

			// Cold prepare on forked child must use exact inherited prompt, NOT server default.
			t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
			factory := func(ctx context.Context, request serveRuntimeRequest) (*serveRuntime, error) {
				runner := newCmdRunner(cfg, cmdRunnerOptions{
					Store:            store,
					Inputs:           request.Inputs,
					SystemMessage:    "SHOULD_NOT_REPLACE_FORK",
					SystemMessageSet: true,
				}).(*cmdRunner)
				env, err := runner.prepare(ctx, runpkg.Request{
					SessionID:        request.SessionID,
					Platform:         runpkg.PlatformWeb,
					Cwd:              request.RuntimeDir,
					DeferSession:     true,
					ProviderInstance: mockprovider.NewMockProvider("mock"),
				}, nil)
				if err != nil {
					return nil, err
				}
				return env.runtime, nil
			}
			srv := &serveServer{
				store:               store,
				cfgRef:              cfg,
				agentRuntimeFactory: factory,
				runtimeFactory:      factory,
				sessionMgr: newServeSessionManager(time.Minute, 10, func(ctx context.Context) (*serveRuntime, error) {
					return factory(ctx, serveRuntimeRequest{})
				}),
			}
			t.Cleanup(srv.sessionMgr.Close)

			rt, err := srv.prepareUIRuntime(ctx, serveRuntimeRequest{
				SessionID:     branch.Session.ID,
				RuntimeDir:    dir,
				RefreshInputs: true,
			}, serveWorkspaceBinding{RuntimeDir: dir})
			if err != nil {
				t.Fatalf("prepareUIRuntime on fork: %v", err)
			}
			if rt.systemPrompt != tc.prompt {
				t.Fatalf("fork runtime systemPrompt = %q, want exact %q", rt.systemPrompt, tc.prompt)
			}

			// Undo on parent keeps parent's pinned prompt window intact.
			mutState, err := undoStore.TranscriptMutationState(ctx, parent.ID)
			if err != nil {
				t.Fatalf("TranscriptMutationState: %v", err)
			}
			if _, err := undoStore.UndoLastUserTurn(ctx, parent.ID, mutState); err != nil {
				t.Fatalf("UndoLastUserTurn: %v", err)
			}
			snap, err := pwStore.LoadPromptWindow(ctx, parent.ID)
			if err != nil || snap.State != session.PromptWindowPinned || snap.Prompt != tc.prompt {
				t.Fatalf("undo altered parent prompt window: %+v err=%v", snap, err)
			}
		})
	}
}

func TestWebCompactionRerendersPublishesAndRetainsOnRenderFailure(t *testing.T) {
	ctx := context.Background()
	coord := NewSessionInputCoordinator()
	t.Cleanup(SwapProcessSessionInputs(coord))
	store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "sessions.db"))
	pwStore, _ := session.AsPromptWindowStore(store)
	dir := t.TempDir()

	sess := &session.Session{
		ID:          session.NewID(),
		Provider:    "mock",
		ProviderKey: "mock",
		Model:       "mock-model",
		Mode:        session.ModeChat,
		CWD:         dir,
	}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	for i, m := range []core.Message{
		core.SystemText("OLD_PROMPT"),
		core.UserText("turn 1"),
		core.AssistantText("reply 1"),
	} {
		if err := store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, m, i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pwStore.PinPromptWindow(ctx, sess.ID, "OLD_PROMPT", session.NormalizePromptWindowBinding("", dir), true); err != nil {
		t.Fatal(err)
	}
	RegisterOwnedSessionInputs(store, sess, SessionInputSelection{
		BasePrompt:   "OLD_PROMPT",
		Prompt:       "OLD_PROMPT",
		PromptFrozen: true,
	})

	rt := &serveRuntime{
		store:            store,
		platform:         "web",
		sessionMeta:      sess,
		systemPrompt:     "OLD_PROMPT",
		baseSystemPrompt: "OLD_PROMPT",
		promptBinding:    InputBinding("", dir),
		promptFrozen:     true,
		settings:         &SessionSettings{SystemPrompt: "OLD_PROMPT", BaseDir: dir},
	}
	rt.inputs.Store(&SessionInputSelection{
		BasePrompt:   "OLD_PROMPT",
		Prompt:       "OLD_PROMPT",
		PromptFrozen: true,
	})

	// 1. Successful compaction renders NEW_PROMPT, commits atomically with
	// boundary, updates result.NextSystemPrompt + rt + coordinator.
	rt.promptRenderer = func(context.Context) (string, error) {
		return "NEW_PROMPT_V2", nil
	}
	compactCtx, nextPrompt, pinBinding, hasPW := rt.prepareCompactionPrompt(ctx, sess.ID)
	if !hasPW || nextPrompt != "NEW_PROMPT_V2" {
		t.Fatalf("prepareCompactionPrompt = (%q, %v), want NEW_PROMPT_V2", nextPrompt, hasPW)
	}
	result := &engine.CompactionResult{
		NewMessages: []core.Message{core.SystemText("OLD_PROMPT"), core.UserText("summary-1")},
		Summary:     "summary-1",
	}
	_, _, refreshed, err := session.ApplyCompaction(compactCtx, store, sess, nil, result)
	if err != nil {
		t.Fatalf("ApplyCompaction 1: %v", err)
	}
	rt.sessionMeta = refreshed
	result.SetSystemPrompt(nextPrompt)
	rt.publishCompactedPrompt(sess.ID, pinBinding, nextPrompt)

	if rt.systemPrompt != "NEW_PROMPT_V2" || rt.inputs.Load().Prompt != "NEW_PROMPT_V2" {
		t.Fatalf("runtime prompt not updated: systemPrompt=%q inputs=%+v", rt.systemPrompt, rt.inputs.Load())
	}
	if result.NextSystemPrompt == nil || *result.NextSystemPrompt != "NEW_PROMPT_V2" {
		t.Fatalf("CompactionResult.NextSystemPrompt = %v", result.NextSystemPrompt)
	}
	if snap, err := pwStore.LoadPromptWindow(ctx, sess.ID); err != nil || snap.Prompt != "NEW_PROMPT_V2" {
		t.Fatalf("durable prompt after compaction 1 = %+v err=%v", snap, err)
	}
	if ready := coord.Ready(store, sess.ID); ready == nil || ready.Prompt != "NEW_PROMPT_V2" {
		t.Fatalf("coordinator prompt after compaction 1 = %+v", ready)
	}

	// 2. Render failure warns and retains NEW_PROMPT_V2 while still committing.
	rt.promptRenderer = func(context.Context) (string, error) {
		return "", errors.New("broken include cycle")
	}
	compactCtx2, nextPrompt2, pinBinding2, hasPW2 := rt.prepareCompactionPrompt(ctx, sess.ID)
	if !hasPW2 || nextPrompt2 != "NEW_PROMPT_V2" {
		t.Fatalf("render failure should retain NEW_PROMPT_V2, got %q (hasPW=%v)", nextPrompt2, hasPW2)
	}
	result2 := &engine.CompactionResult{
		NewMessages: []core.Message{core.SystemText("NEW_PROMPT_V2"), core.UserText("summary-2")},
		Summary:     "summary-2",
	}
	if _, _, refreshed2, err := session.ApplyCompaction(compactCtx2, store, rt.sessionMeta, nil, result2); err != nil {
		t.Fatalf("ApplyCompaction 2: %v", err)
	} else {
		rt.sessionMeta = refreshed2
	}
	rt.publishCompactedPrompt(sess.ID, pinBinding2, nextPrompt2)
	if snap, err := pwStore.LoadPromptWindow(ctx, sess.ID); err != nil || snap.Prompt != "NEW_PROMPT_V2" {
		t.Fatalf("durable prompt after render-error compaction = %+v err=%v", snap, err)
	}
}

func TestWebConcurrentColdPrepareConvergesOnOnePinnedPrompt(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
	store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "sessions.db"))
	pwStore, _ := session.AsPromptWindowStore(store)
	cfg := &config.Config{
		DefaultProvider: "mock",
		Providers:       map[string]config.ProviderConfig{"mock": {Model: "mock-model"}},
	}
	dir := t.TempDir()
	sess := &session.Session{
		ID:          session.NewID(),
		Provider:    "mock",
		ProviderKey: "mock",
		Model:       "mock-model",
		Mode:        session.ModeChat,
		CWD:         dir,
	}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if err := pwStore.InvalidatePromptWindow(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}

	var seq atomic.Int32
	factory := func(ctx context.Context, request serveRuntimeRequest) (*serveRuntime, error) {
		n := seq.Add(1)
		prompt := "DYNAMIC_" + string(rune('A'+n-1))
		runner := newCmdRunner(cfg, cmdRunnerOptions{
			Store:            store,
			Inputs:           request.Inputs,
			SystemMessage:    prompt,
			SystemMessageSet: true,
		}).(*cmdRunner)
		env, err := runner.prepare(ctx, runpkg.Request{
			SessionID:        request.SessionID,
			Platform:         runpkg.PlatformWeb,
			Cwd:              request.RuntimeDir,
			DeferSession:     true,
			ProviderInstance: mockprovider.NewMockProvider("mock"),
		}, nil)
		if err != nil {
			return nil, err
		}
		return env.runtime, nil
	}
	srv := &serveServer{
		store:               store,
		cfgRef:              cfg,
		agentRuntimeFactory: factory,
		runtimeFactory:      factory,
		sessionMgr: newServeSessionManager(time.Minute, 10, func(ctx context.Context) (*serveRuntime, error) {
			return factory(ctx, serveRuntimeRequest{})
		}),
	}
	t.Cleanup(srv.sessionMgr.Close)

	const workers = 4
	results := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			rt, err := srv.prepareUIRuntime(ctx, serveRuntimeRequest{
				SessionID:     sess.ID,
				RuntimeDir:    dir,
				RefreshInputs: true,
			}, serveWorkspaceBinding{RuntimeDir: dir})
			if err != nil {
				errs[idx] = err
				return
			}
			results[idx] = rt.systemPrompt
		}(i)
	}
	wg.Wait()

	snap, err := pwStore.LoadPromptWindow(ctx, sess.ID)
	if err != nil || snap.State != session.PromptWindowPinned {
		t.Fatalf("final snap = %+v err=%v", snap, err)
	}
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d error: %v", i, errs[i])
		}
		if results[i] != snap.Prompt {
			t.Fatalf("worker %d got %q, durable pinned=%q", i, results[i], snap.Prompt)
		}
	}
}

func TestCompatAPIDoesNotPinOrMutatePromptWindow(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
	store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "sessions.db"))
	pwStore, _ := session.AsPromptWindowStore(store)
	cfg := &config.Config{
		DefaultProvider: "mock",
		Providers:       map[string]config.ProviderConfig{"mock": {Model: "mock-model"}},
	}
	sess := &session.Session{
		ID:          session.NewID(),
		Provider:    "mock",
		ProviderKey: "mock",
		Model:       "mock-model",
		Mode:        session.ModeChat,
		CWD:         t.TempDir(),
	}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	factory := func(ctx context.Context, request serveRuntimeRequest) (*serveRuntime, error) {
		runner := newCmdRunner(cfg, cmdRunnerOptions{
			Store:            store,
			SystemMessage:    "COMPAT_PROMPT",
			SystemMessageSet: true,
		}).(*cmdRunner)
		env, err := runner.prepare(ctx, runpkg.Request{
			SessionID:        request.SessionID,
			Platform:         runpkg.PlatformWeb,
			Cwd:              request.RuntimeDir,
			DeferSession:     true,
			ProviderInstance: mockprovider.NewMockProvider("mock"),
		}, nil)
		if err != nil {
			return nil, err
		}
		return env.runtime, nil
	}
	srv := &serveServer{
		store:               store,
		cfgRef:              cfg,
		agentRuntimeFactory: factory,
		runtimeFactory:      factory,
		sessionMgr: newServeSessionManager(time.Minute, 10, func(ctx context.Context) (*serveRuntime, error) {
			return factory(ctx, serveRuntimeRequest{})
		}),
	}
	t.Cleanup(srv.sessionMgr.Close)

	if _, _, err := srv.runtimeForRequest(ctx, sess.ID); err != nil {
		t.Fatalf("runtimeForRequest: %v", err)
	}
	snap, err := pwStore.LoadPromptWindow(ctx, sess.ID)
	if err != nil {
		t.Fatalf("LoadPromptWindow: %v", err)
	}
	if snap.State != session.PromptWindowNone {
		t.Fatalf("compat API unexpectedly mutated prompt window: %+v", snap)
	}
}

// A compaction can be the first owner action after restart. Summarize A,
// publish B and continue on B even after another restart with default C.
func TestWebPromptWindowColdCompaction(t *testing.T) {
	for _, kind := range []string{"manual", "idle"} {
		t.Run(kind, func(t *testing.T) {
			store, path := openActiveTestStore(t)
			start := func(prompt string) (*serveServer, *idleTestProvider) {
				t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
				p := &idleTestProvider{MockProvider: mockprovider.NewMockProvider("mock").AddTextResponse("a reply").AddTextResponse("another reply")}
				s := newIdleTestServer(t, store, p)
				s.runtimeFactory = func(ctx context.Context, req serveRuntimeRequest) (*serveRuntime, error) {
					runner := newCmdRunner(s.cfgRef, cmdRunnerOptions{Store: store, Inputs: req.Inputs, SystemMessage: prompt, SystemMessageSet: true}).(*cmdRunner)
					env, err := runner.prepare(ctx, runpkg.Request{SessionID: req.SessionID, Platform: runpkg.PlatformWeb, DeferSession: true, ProviderInstance: p}, nil)
					if err != nil {
						return nil, err
					}
					return env.runtime, nil
				}
				return s, p
			}
			check := func(p *idleTestProvider, want string) {
				t.Helper()
				reqs := p.RecordedRequests()
				if len(reqs) == 0 {
					t.Fatal("no provider request")
				}
				if got := systemPromptFromMessages(reqs[len(reqs)-1].Messages); got != want {
					t.Fatalf("last request system = %q; want %q", got, want)
				}
			}
			s, p := start("A")
			id := completeIdleTestResponse(t, s, "", "", "first", "first question", "").sessionID
			check(p, "A")
			prev := idleTestPrevious(t, store, id)
			s, p = start("B")
			policy := ""
			if kind == "manual" {
				r := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+id+"/runtime/compact", strings.NewReader("{}"))
				r.Header.Set("X-Term-LLM-UI-Version", "test")
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				s.handleSessionByID(w, r)
				if w.Code != http.StatusAccepted {
					t.Fatalf("compact: %d %s", w.Code, w.Body)
				}
				if activity := waitForServeCompaction(t, s, id); activity.Status != "completed" {
					t.Fatalf("compact: %+v", activity)
				}
				check(p, "A")
				prev = idleTestPrevious(t, store, id) // Manual compaction published its own transcript boundary.
			} else {
				ageIdleTestTip(t, path, id, 6*time.Hour)
				policy = testIdlePolicy
			}
			completeIdleTestResponse(t, s, id, prev, "second", "second question", policy)
			check(p, "B")
			sess, err := store.Get(t.Context(), id)
			if err != nil || sess.CompactionCount != 1 {
				t.Fatalf("expected one durable compaction: %+v %v", sess, err)
			}
			s, p = start("C")
			completeIdleTestResponse(t, s, id, idleTestPrevious(t, store, id), "third", "third question", "")
			check(p, "B")
		})
	}
}

func TestWebCompactionRetiresStalePromptTickets(t *testing.T) {
	store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "sessions.db"))
	c := NewSessionInputCoordinator()
	binding := InputBinding("agent", "")
	id := session.NewID()
	acquire := func() *SessionInputTicket {
		t.Helper()
		ticket, err := c.Acquire(t.Context(), store, id, binding)
		if err != nil {
			t.Fatal(err)
		}
		return ticket
	}
	first := acquire().Finish(SessionInputSelection{Prompt: "A", PromptFrozen: true, Tools: "glob"})
	stale := acquire()
	second := c.UpdatePrompt(store, id, binding, "B")
	if stale.Current() || stale.Selected() != first || second.Tools != "glob" || acquire().Selected() != second {
		t.Fatal("ticket for A can install after B committed")
	}
	c.AgentChanged("agent")
	pending := acquire()
	if !pending.AgentEdited() || pending.Previous() != second {
		t.Fatal("missing prior selection")
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 100 {
			pending.Previous()
			pending.AgentEdited()
			stale.Selected()
		}
	}()
	var next *SessionInputSelection
	for range 100 {
		next = c.UpdatePrompt(store, id, binding, "C")
	}
	wg.Wait()
	if !pending.AgentEdited() || pending.Previous() != next || next.Tools != "glob" {
		t.Fatal("compaction lost the pending tool change or latest prompt")
	}
	pending.Fail()
	if c.Ready(store, id) != next {
		t.Fatal("failed rebuild rolled back past a committed compaction")
	}
}
