package serve

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestPersonalHistoryAdmission(t *testing.T) {
	s := &serveServer{cfg: serveServerConfig{ui: true}, cfgRef: &config.Config{Web: config.WebConfig{SessionHistoryAgents: []string{"assistant"}}}}
	ctx := t.Context()
	if s.personalHistoryAgents(ctx, false) != nil || s.personalHistoryAgents(linkedPolicyRequest("GET", "/", "", policyTestPrincipal("linked")).Context(), true) != nil {
		t.Fatal("untrusted run admitted")
	}
	run := &responseRun{sessionID: "current", personalHistoryAgents: s.personalHistoryAgents(ctx, true)}
	owner := withResponseRunContext(ctx, run)
	rt := &serveRuntime{platform: "web", agentName: "assistant", mcpIdentity: "assistant"}
	if got := rt.personalHistoryAgent(owner, "current", false); got != "assistant" {
		t.Fatalf("owner grant %q", got)
	}
	if rt.personalHistoryAgent(ctx, "current", false) != "" || rt.personalHistoryAgent(owner, "current", true) != "" || rt.personalHistoryAgent(owner, "child", false) != "" {
		t.Fatal("inherited history grant")
	}
	for _, v := range []struct{ platform, identity, name string }{{"web", "", "assistant"}, {"web", "elsewhere", "elsewhere"}, {"web", "assistant", "developer"}, {"jobs", "assistant", "assistant"}, {"telegram", "assistant", "assistant"}} {
		rt.platform, rt.mcpIdentity, rt.agentName = v.platform, v.identity, v.name
		if rt.personalHistoryAgent(owner, "current", false) != "" {
			t.Fatalf("unexpected grant for %+v", v)
		}
	}
}

type recallProvider struct {
	serveRuntimeCompactionProvider
	usage   int
	history bool
	asked   bool
}

func (p *recallProvider) Stream(_ context.Context, req core.Request) (core.Stream, error) {
	p.calls = append(p.calls, req)
	last := core.MessageText(req.Messages[len(req.Messages)-1])
	var events []core.Event
	switch {
	case strings.Contains(last, "compact continuation brief") || strings.Contains(last, "Create a detailed summary of the conversation history"):
		events = []core.Event{{Type: core.EventTextDelta, Text: "A test summary without the original requirement."}}
	case !p.history && len(p.calls) == 1:
		events = []core.Event{{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "pending", Name: "serve_runtime_test_tool", Arguments: json.RawMessage(`{}`)}}, {Type: core.EventUsage, Use: &core.Usage{InputTokens: p.usage, OutputTokens: 10}}}
	case !p.asked:
		p.asked = true
		args := `{"view":"prompts","at":"start"}`
		if p.history {
			args = `{"view":"prompts","session_id":"previous"}`
		}
		events = []core.Event{{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "lookup", Name: core.SessionReadToolName, Arguments: json.RawMessage(args)}}}
	default:
		events = []core.Event{{Type: core.EventTextDelta, Text: "Done."}, {Type: core.EventDone, HasFinalAnswer: true}}
	}
	return &serveRuntimeTestStream{events: events}, nil
}

// Cross the real run/engine/callback/SQLite boundary, not just a mock gate.
func TestSessionRecallPersistedRun(t *testing.T) {
	llm.RegisterConfigLimits([]llm.ConfigModelLimit{{Provider: "serve-runtime-compact", Model: "compact-runtime", InputLimit: 8192}})
	defer llm.RegisterConfigLimits(nil)
	for _, tc := range []struct {
		name    string
		usage   int
		history bool
	}{{"soft", 7440, false}, {"hard_with_pending_call", 8160, false}, {"history_from_first_request", 0, true}} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			ctx := t.Context()
			source := "current"
			if tc.history {
				source = "previous"
				ctx = withResponseRunContext(ctx, &responseRun{sessionID: "current", personalHistoryAgents: []string{"assistant"}})
			}
			var live *session.Session
			for _, id := range []string{"current", "previous"} {
				s := &session.Session{ID: id, Agent: "assistant", Mode: session.ModeChat, Origin: session.OriginWeb, CompactionSeq: -1}
				if err := store.Create(ctx, s); err != nil {
					t.Fatal(err)
				}
				if id == "current" {
					live = s
				}
			}
			original := []core.Message{core.UserText("Use exactly seven mangoes."), core.AssistantText("Understood.")}
			for _, m := range original {
				if err := store.AddMessage(ctx, source, session.NewMessage(source, m, -1)); err != nil {
					t.Fatal(err)
				}
			}
			reg, err := tools.NewLocalToolRegistry(&tools.ToolConfig{Enabled: []string{core.SessionSearchToolName, core.SessionReadToolName}}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			p := &recallProvider{usage: tc.usage, history: tc.history}
			eng := engine.NewEngine(p, nil)
			reg.RegisterWithEngine(eng)
			tool := &serveRuntimeTestTool{}
			if err := eng.RegisterTool(tool); err != nil {
				t.Fatal(err)
			}
			rt := &serveRuntime{provider: p, providerKey: p.Name(), engine: eng, store: store, sessionMeta: live, autoCompact: true, defaultModel: "compact-runtime", platform: "web", agentName: "assistant", mcpIdentity: "assistant"}
			if !tc.history {
				rt.history, rt.historyPersisted = original, true
			}
			req := core.Request{Model: "compact-runtime", SessionID: "current", Tools: append(reg.GetSpecs(), tool.Spec()), MaxTurns: 6}
			if _, err := rt.Run(ctx, true, tc.history, []core.Message{core.UserText("Continue.")}, req); err != nil {
				t.Fatal(err)
			}
			hasRead := func(r core.Request) bool {
				return slices.ContainsFunc(r.Tools, func(s core.ToolSpec) bool { return s.Name == core.SessionReadToolName })
			}
			if len(p.calls) < 2 || hasRead(p.calls[0]) != tc.history || !hasRead(p.calls[len(p.calls)-1]) {
				t.Fatalf("unexpected offers: %v", recallOffers(p.calls))
			}
			rows, err := store.GetMessages(ctx, "current", 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			var prompts, pending, results, lookups int
			for _, m := range rows {
				if m.CompactionTail {
					continue
				}
				if strings.Contains(m.TextContent, "Earlier messages are available.") {
					t.Fatal("cue persisted")
				}
				if m.TextContent == "Use exactly seven mangoes." {
					prompts++
				}
				for _, part := range m.Parts {
					if c := part.ToolCall; c != nil && c.ID == "pending" {
						pending++
					}
					if r := part.ToolResult; r != nil {
						switch r.ID {
						case "pending":
							results++
						case "lookup":
							lookups++
							if strings.Count(r.Content, "seven mangoes") != 1 {
								t.Errorf("recall returned %s", r.Content)
							}
						}
					}
				}
			}
			if lookups != 1 || (!tc.history && (prompts != 1 || pending != 1 || results != 1)) {
				t.Fatalf("prompts=%d pending=%d results=%d lookups=%d; offers=%v", prompts, pending, results, lookups, recallOffers(p.calls))
			}
		})
	}
}
func recallOffers(calls []core.Request) [][]string {
	var offers [][]string
	for _, r := range calls {
		var names []string
		for _, v := range r.Tools {
			names = append(names, v.Name)
		}
		offers = append(offers, names)
	}
	return offers
}
