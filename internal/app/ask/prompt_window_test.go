package ask

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appserve "github.com/term-llm/term-llm/internal/app/serve"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
)

func setupAskPromptWindowEnv(t *testing.T) (dbPath, workspace, agentDir, recentPath string) {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	xdg := filepath.Join(home, ".config")
	cfgDir := filepath.Join(xdg, "term-llm")
	agentDir = filepath.Join(cfgDir, "agents", "probe")
	memDir := filepath.Join(agentDir, "memory")
	workspace = filepath.Join(root, "project")
	dbPath = filepath.Join(root, "sessions.db")
	for _, dir := range []string{memDir, workspace} {
		must.NoErr(t, os.MkdirAll(dir, 0755))
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Chdir(workspace)

	cfgYAML := fmt.Sprintf("default_provider: mock\nproviders:\n  mock:\n    model: mock-model\nsessions:\n  enabled: true\n  path: %q\nskills:\n  enabled: false\n", dbPath)
	must.NoErr(t, os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(cfgYAML), 0644))
	agentYAML := "name: probe\ndescription: probe\nagents_md: \"false\"\nskills: \"none\"\ntools:\n  enabled: [read_file, shell]\n"
	must.NoErr(t, os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte(agentYAML), 0644))
	must.NoErr(t, os.WriteFile(filepath.Join(agentDir, "system.md"), []byte("IDENTITY_A\n{{file:memory/recent.md}}\nPOLICY_A"), 0644))
	recentPath = filepath.Join(memDir, "recent.md")
	must.NoErr(t, os.WriteFile(recentPath, []byte("RECENT_A"), 0644))
	return dbPath, workspace, agentDir, recentPath
}

func extractSystemPrompts(req core.Request) []string {
	var out []string
	for _, msg := range req.Messages {
		if msg.Role == core.RoleSystem {
			out = append(out, core.MessageText(msg))
		}
	}
	return out
}

func hasToolNamed(req core.Request, name string) bool {
	for _, tool := range req.Tools {
		if tool.Name == name {
			return true
		}
	}
	return false
}

func TestAskPromptWindowColdResumeBrokenIncludeLiveRevocationAndOverrides(t *testing.T) {
	ctx := context.Background()
	dbPath, _, agentDir, recentPath := setupAskPromptWindowEnv(t)

	runTurn := func(opts Options) (*mockprovider.MockProvider, string) {
		t.Helper()
		t.Cleanup(appserve.SwapProcessSessionInputs(appserve.NewSessionInputCoordinator()))
		p := mockprovider.NewMockProvider("mock").WithCapabilities(core.Capabilities{ToolCalls: true}).AddTextResponse("ok")
		var out bytes.Buffer
		deps := testDependencies(&out, &out)
		deps.SessionStore.DBPath = dbPath
		deps.NewProvider = func(*config.Config, bool) (core.Provider, error) { return p, nil }
		opts.Text, opts.Porcelain, opts.MaxTurns = true, true, 10
		if err := Run(ctx, []string{"hello"}, opts, deps); err != nil {
			t.Fatalf("ask.Run(%+v): %v\n%s", opts, err, out.String())
		}
		store := sessiontest.Open(t, dbPath)
		cur, err := store.GetCurrent(ctx)
		if err != nil || cur == nil {
			t.Fatalf("GetCurrent: %+v %v", cur, err)
		}
		return p, cur.ID
	}

	// Turn 1: fresh session with agent probe freezes assembled prompt.
	p1, sid := runTurn(Options{Agent: "probe"})
	wantInitial := "IDENTITY_A\nRECENT_A\nPOLICY_A"
	if got := extractSystemPrompts(p1.Requests[0]); len(got) != 1 || got[0] != wantInitial {
		t.Fatalf("initial prompt = %q, want %q", got, wantInitial)
	}
	if !hasToolNamed(p1.Requests[0], "shell") || !hasToolNamed(p1.Requests[0], "read_file") {
		t.Fatalf("initial tools missing shell/read_file: %+v", p1.Requests[0].Tools)
	}

	// Seed provider state and record transcript_rev to prove no-op resume protects both.
	store := sessiontest.Open(t, dbPath)
	must.NoErr(t, store.SaveProviderState(ctx, sid, "mock", []byte("warm-checkpoint")))

	// Edit system.md to include a broken cyclic include (and delete recent.md).
	must.NoErr(t, os.WriteFile(filepath.Join(agentDir, "cycle_a.md"), []byte("{{file:cycle_b.md}}"), 0644))
	must.NoErr(t, os.WriteFile(filepath.Join(agentDir, "cycle_b.md"), []byte("{{file:cycle_a.md}}"), 0644))
	must.NoErr(t, os.WriteFile(filepath.Join(agentDir, "system.md"), []byte("IDENTITY_B\n{{file:cycle_a.md}}\n"), 0644))
	must.NoErr(t, os.Remove(recentPath))

	// Prove a fresh ask.Run genuinely fails when expanding the cyclic include.
	{
		restore := appserve.SwapProcessSessionInputs(appserve.NewSessionInputCoordinator())
		pFresh := mockprovider.NewMockProvider("mock").WithCapabilities(core.Capabilities{ToolCalls: true}).AddTextResponse("ok")
		var out bytes.Buffer
		deps := testDependencies(&out, &out)
		deps.SessionStore.DBPath = dbPath
		deps.NewProvider = func(*config.Config, bool) (core.Provider, error) { return pFresh, nil }
		err := Run(ctx, []string{"fresh-cycle-check"}, Options{Agent: "probe", Text: true, Porcelain: true, MaxTurns: 10}, deps)
		restore()
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "cycle") {
			t.Fatalf("expected fresh ask.Run to fail on cyclic include, got err=%v", err)
		}
	}

	// Cold plain resume must keep exact frozen prompt, skip broken cyclic include expansion, and protect provider state.
	p2, _ := runTurn(Options{Resume: sid, Changed: FlagState{Resume: true}})
	if got := extractSystemPrompts(p2.Requests[0]); len(got) != 1 || got[0] != wantInitial {
		t.Fatalf("cold resume prompt = %q, want frozen %q", got, wantInitial)
	}
	if blob, err := store.LoadProviderState(ctx, sid, "mock"); err != nil || string(blob) != "warm-checkpoint" {
		t.Fatalf("no-op cold resume cleared provider state: %q %v", blob, err)
	}

	// Revoke shell from agent.yaml; cold resume must enforce live revocation while keeping frozen prompt.
	revokedYAML := "name: probe\ndescription: probe\nagents_md: \"false\"\nskills: \"none\"\ntools:\n  enabled: [read_file]\n"
	must.NoErr(t, os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte(revokedYAML), 0644))
	p3, _ := runTurn(Options{Resume: sid, Changed: FlagState{Resume: true}})
	if got := extractSystemPrompts(p3.Requests[0]); len(got) != 1 || got[0] != wantInitial {
		t.Fatalf("revocation resume mutated prompt = %q, want %q", got, wantInitial)
	}
	if hasToolNamed(p3.Requests[0], "shell") || !hasToolNamed(p3.Requests[0], "read_file") {
		t.Fatalf("revoked shell still registered: %+v", p3.Requests[0].Tools)
	}

	// Explicit --system-message override updates pin and persists across later plain cold resume.
	p4, _ := runTurn(Options{Resume: sid, SystemMessage: "OVERRIDE_PROMPT", Changed: FlagState{Resume: true, System: true}})
	if got := extractSystemPrompts(p4.Requests[0]); len(got) != 1 || got[0] != "OVERRIDE_PROMPT" {
		t.Fatalf("explicit override prompt = %q", got)
	}
	p5, _ := runTurn(Options{Resume: sid, Changed: FlagState{Resume: true}})
	if got := extractSystemPrompts(p5.Requests[0]); len(got) != 1 || got[0] != "OVERRIDE_PROMPT" {
		t.Fatalf("plain resume after override = %q, want OVERRIDE_PROMPT", got)
	}

	// Explicit empty "" and whitespace-only "  \t\n" prompts freeze verbatim across plain cold resume.
	for _, tc := range []struct {
		name  string
		value string
		want  []string
	}{
		{"empty", "", nil},
		{"whitespace", "  \t\n", []string{"  \t\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pFresh, id := runTurn(Options{Agent: "probe", SystemMessage: tc.value, Changed: FlagState{System: true}})
			if got := extractSystemPrompts(pFresh.Requests[0]); len(got) != len(tc.want) || (len(got) == 1 && got[0] != tc.want[0]) {
				t.Fatalf("fresh %s prompt = %q, want %q", tc.name, got, tc.want)
			}
			pResume, _ := runTurn(Options{Resume: id, Changed: FlagState{Resume: true}})
			if got := extractSystemPrompts(pResume.Requests[0]); len(got) != len(tc.want) || (len(got) == 1 && got[0] != tc.want[0]) {
				t.Fatalf("cold resume %s prompt = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

func TestAskCompactionRerendersPromptAndRetainsOnRenderOrCommitFailure(t *testing.T) {
	ctx := context.Background()
	store := sessiontest.New(t)
	t.Cleanup(appserve.SwapProcessSessionInputs(appserve.NewSessionInputCoordinator()))

	sess := &session.Session{ID: session.NewID(), Agent: "probe", CWD: t.TempDir(), Provider: "mock", Model: "mock-model", Mode: session.ModeAsk}
	must.NoErr(t, store.Create(ctx, sess))
	binding := appserve.InputBinding(sess.Agent, sess.CWD)
	normBinding := session.NormalizePromptWindowBinding(binding.Agent, binding.Dir)
	must.NoErr(t, must.ErrOf(session.PinPromptWindow(ctx, store, sess.ID, "OLD_PROMPT", normBinding, true)))
	must.NoErr(t, store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, core.SystemText("OLD_PROMPT"), 0)))
	must.NoErr(t, store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, core.UserText("u1"), 1)))

	// 1. Successful re-render updates DB atomically, mutates CompactionResult for active loop, and updates coordinator.
	currentPrompt := "OLD_PROMPT"
	var stderr bytes.Buffer
	renderPrompt := "NEW_PROMPT_AFTER_COMPACT"
	var renderErr error
	cb := newAskCompactionCallback(nil, store, &sess, CompactionHooks{
		CurrentPrompt: &currentPrompt,
		Binding:       binding,
		Stderr:        &stderr,
		RenderPrompt: func(context.Context) (string, error) {
			if renderErr != nil {
				return "", renderErr
			}
			return renderPrompt, nil
		},
	})
	res := &engine.CompactionResult{
		NewMessages: []core.Message{core.SystemText("OLD_PROMPT"), core.UserText("[Context Compaction]\nsummary")},
	}
	must.NoErr(t, cb(ctx, res), "compaction callback")
	if res.NextSystemPrompt == nil || *res.NextSystemPrompt != "NEW_PROMPT_AFTER_COMPACT" {
		t.Fatalf("result.NextSystemPrompt = %v, want NEW_PROMPT_AFTER_COMPACT", res.NextSystemPrompt)
	}
	if core.MessageText(res.NewMessages[0]) != "NEW_PROMPT_AFTER_COMPACT" {
		t.Fatalf("active loop result.NewMessages[0] = %q", core.MessageText(res.NewMessages[0]))
	}
	pw, _ := session.AsPromptWindowStore(store)
	win, err := pw.LoadPromptWindow(ctx, sess.ID)
	if err != nil || win.Prompt != "NEW_PROMPT_AFTER_COMPACT" {
		t.Fatalf("durable prompt window after compaction = %+v %v", win, err)
	}
	if ready := appserve.ProcessSessionInputs().Ready(store, sess.ID); ready == nil || ready.Prompt != "NEW_PROMPT_AFTER_COMPACT" {
		t.Fatalf("coordinator not updated after compaction: %+v", ready)
	}

	// 2. Render failure warns and retains the previous prompt without failing compaction.
	renderErr = errors.New("broken include")
	res2 := &engine.CompactionResult{
		NewMessages: []core.Message{core.SystemText("NEW_PROMPT_AFTER_COMPACT"), core.UserText("[Context Compaction]\nsummary 2")},
	}
	must.NoErr(t, cb(ctx, res2), "compaction should succeed retaining old prompt on render error")
	if !strings.Contains(stderr.String(), "broken include") {
		t.Fatalf("expected warning on render failure, got %q", stderr.String())
	}
	if core.MessageText(res2.NewMessages[0]) != "NEW_PROMPT_AFTER_COMPACT" {
		t.Fatalf("render failure did not retain old prompt: %q", core.MessageText(res2.NewMessages[0]))
	}
	win2, _ := pw.LoadPromptWindow(ctx, sess.ID)
	if win2.Prompt != "NEW_PROMPT_AFTER_COMPACT" {
		t.Fatalf("durable prompt lost on render failure: %+v", win2)
	}
}
