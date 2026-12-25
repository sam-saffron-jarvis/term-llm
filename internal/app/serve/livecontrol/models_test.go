package livecontrol

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/live"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestModelToolsSchemaAndValidation(t *testing.T) {
	listSpec := (&ListModelsTool{}).Spec()
	if listSpec.Name != ListModelsToolName {
		t.Fatalf("list spec name = %q", listSpec.Name)
	}
	listProps := listSpec.Schema["properties"].(map[string]any)
	if _, hasSession := listProps["session_id"]; hasSession || len(listProps) != 3 {
		t.Fatalf("list_models properties = %#v", listProps)
	}
	switchSpec := (&SwitchModelTool{}).Spec()
	if switchSpec.Name != SwitchModelToolName {
		t.Fatalf("switch spec name = %q", switchSpec.Name)
	}
	switchProps := switchSpec.Schema["properties"].(map[string]any)
	if _, hasSession := switchProps["session_id"]; hasSession || len(switchProps) != 2 || switchProps["effort"] == nil {
		t.Fatalf("switch_model properties = %#v", switchProps)
	}
	if req, _ := switchSpec.Schema["required"].([]any); len(req) != 1 || req[0] != "target" {
		t.Fatalf("switch_model required = %#v", switchSpec.Schema["required"])
	}

	calls := 0
	fn := func(_ context.Context, req ModelRequest) (string, error) {
		calls++
		return `{"status":"listed","current":{"provider":"openai","model":"sol","label":"sol"}}`, nil
	}
	for name, ctx := range map[string]context.Context{
		"unbound":       core.ContextWithSessionID(context.Background(), "chat"),
		"no session":    ContextWithLiveModels(context.Background(), "chat", fn),
		"nil callback":  core.ContextWithSessionID(ContextWithLiveModels(context.Background(), "chat", nil), "chat"),
		"empty session": core.ContextWithSessionID(ContextWithLiveModels(context.Background(), "", fn), "chat"),
		"other session": core.ContextWithSessionID(ContextWithLiveModels(context.Background(), "other", fn), "chat"),
	} {
		for _, tool := range []core.Tool{&ListModelsTool{}, &SwitchModelTool{}} {
			_, err := tool.Execute(ctx, json.RawMessage(`{"target":"astra"}`))
			var te *tools.ToolError
			if !errors.As(err, &te) || te.Type != tools.ErrPermissionDenied {
				t.Fatalf("%s %s err = %v, want ErrPermissionDenied", name, tool.Spec().Name, err)
			}
		}
	}

	ctx := core.ContextWithSessionID(ContextWithLiveModels(context.Background(), "chat", fn), "chat")
	for _, bad := range []string{`{}`, `{"target":""}`, `{"target":"   "}`, `{"model":"astra"}`, `{"target":"astra","session_id":"chat"}`, `null`, `[]`, ``} {
		_, err := (&SwitchModelTool{}).Execute(ctx, json.RawMessage(bad))
		var te *tools.ToolError
		if !errors.As(err, &te) || te.Type != tools.ErrInvalidParams {
			t.Fatalf("switch_model(%s) err = %v, want ErrInvalidParams", bad, err)
		}
	}
	for _, bad := range []string{`{"session_id":"chat"}`, `{"target":"astra"}`, `null`, `[]`} {
		_, err := (&ListModelsTool{}).Execute(ctx, json.RawMessage(bad))
		var te *tools.ToolError
		if !errors.As(err, &te) || te.Type != tools.ErrInvalidParams {
			t.Fatalf("list_models(%s) err = %v, want ErrInvalidParams", bad, err)
		}
	}
	if calls != 0 {
		t.Fatalf("invalid or unauthorized calls reached host: %d", calls)
	}
	if _, err := (&ListModelsTool{}).Execute(ctx, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("list_models({}) err = %v", err)
	}
	if _, err := (&ListModelsTool{}).Execute(ctx, nil); err != nil {
		t.Fatalf("list_models(nil) err = %v", err)
	}
}

func TestResolveModelOutcomeMatrixAndGuards(t *testing.T) {
	t.Run("switched bare spoken target stops turn after one call", func(t *testing.T) {
		var seen []string
		provider := mockprovider.NewMockProvider("model").
			AddToolCall("sw", SwitchModelToolName, map[string]any{"target": "Astra"}).
			AddTextResponse("Done")
		host := &controlHost{
			provider: provider,
			modelControl: func(_ context.Context, req ModelRequest) (string, error) {
				seen = append(seen, req.Target)
				return `{"status":"switched","current":{"provider":"openai","model":"astra","label":"Astra"},"previous":{"provider":"openai","model":"sol","label":"Sol"}}`, nil
			},
		}
		out, err := NewExecutor(host).ResolveModel(context.Background(), "chat", live.RouteRequest{Input: "switch to Astra"})
		if err != nil || out.Kind != ModelSwitched || !strings.Contains(out.Answer, "Astra (openai)") {
			t.Fatalf("outcome = %+v, %v", out, err)
		}
		if !slices.Equal(seen, []string{"Astra"}) || host.modelAuthorized != "chat" || host.authorized != "" {
			t.Fatalf("seen=%v host=%+v", seen, host)
		}
		if reqs := provider.RecordedRequests(); len(reqs) != 1 || !slices.Equal(toolSpecNames(reqs[0]), []string{ListModelsToolName, SwitchModelToolName}) {
			t.Fatalf("requests = %d, tools = %v", len(reqs), toolSpecNames(reqs[0]))
		}
	})

	t.Run("ambiguous stops immediately with no speculative retry", func(t *testing.T) {
		calls := 0
		provider := mockprovider.NewMockProvider("model").
			AddToolCall("sw1", SwitchModelToolName, map[string]any{"target": "Astra"}).
			AddToolCall("sw2", SwitchModelToolName, map[string]any{"target": "chatgpt:astra"}).
			AddTextResponse("Switched to ChatGPT Astra!")
		host := &controlHost{
			provider: provider,
			modelControl: func(_ context.Context, req ModelRequest) (string, error) {
				calls++
				return `{"status":"ambiguous","current":{"provider":"openai","model":"sol","label":"Sol"},"matches":[{"provider":"chatgpt","model":"astra","label":"Astra"},{"provider":"openai","model":"astra","label":"Astra"}]}`, nil
			},
		}
		out, err := NewExecutor(host).ResolveModel(context.Background(), "chat", live.RouteRequest{Input: "Can you swap to Astra?"})
		if err != nil || out.Kind != ModelAmbiguous || calls != 1 {
			t.Fatalf("outcome = %+v, err=%v, calls=%d", out, err, calls)
		}
		if strings.Contains(strings.ToLower(out.Answer), "switched") || !strings.Contains(out.Answer, "Astra (chatgpt)") || !strings.Contains(out.Answer, "Astra (openai)") {
			t.Fatalf("ambiguous answer = %q", out.Answer)
		}
	})

	t.Run("current model question does not fetch alternatives", func(t *testing.T) {
		provider := mockprovider.NewMockProvider("model").AddToolCall("ls", ListModelsToolName, map[string]any{"current_only": true}).AddTextResponse("You are now on Astra")
		host := &controlHost{provider: provider, modelControl: func(_ context.Context, req ModelRequest) (string, error) {
			if !req.CurrentOnly {
				t.Error("searched instead of inspecting")
			}
			return `{"status":"listed","current":{"provider":"openai","model":"sol","label":"Sol"}}`, nil
		}}
		out, err := NewExecutor(host).ResolveModel(t.Context(), "chat", live.RouteRequest{Input: "which model are we using?"})
		if err != nil || out.Kind != ModelListed || out.Answer != "Current model: Sol (openai) at default effort." {
			t.Fatalf("outcome = %+v, %v", out, err)
		}
	})

	t.Run("list_models prose claiming a switch is rejected", func(t *testing.T) {
		provider := mockprovider.NewMockProvider("model").
			AddToolCall("ls", ListModelsToolName, map[string]any{}).
			AddTextResponse("I switched to Astra.")
		host := &controlHost{
			provider: provider,
			modelControl: func(context.Context, ModelRequest) (string, error) {
				return `{"status":"listed","current":{"provider":"openai","model":"sol","label":"Sol"}}`, nil
			},
		}
		out, err := NewExecutor(host).ResolveModel(context.Background(), "chat", live.RouteRequest{Input: "what model?"})
		if err != nil || out.Kind != ModelListed || strings.Contains(strings.ToLower(out.Answer), "switched") || !strings.Contains(out.Answer, "Sol (openai)") {
			t.Fatalf("outcome = %+v, %v", out, err)
		}
	})

	t.Run("not found and unavailable never report false success", func(t *testing.T) {
		for _, tc := range []struct {
			name, body, wantSub string
			wantKind            ModelOutcomeKind
		}{
			{"not_found", `{"status":"not_found","current":{"provider":"openai","model":"sol","label":"Sol"}}`, "stayed on Sol (openai)", ModelNotFound},
			{"unavailable", `{"status":"unavailable","current":{"provider":"openai","model":"sol","label":"Sol"},"reason":"This conversation is busy. Try again when the turn finishes."}`, "busy", ModelUnavailable},
		} {
			t.Run(tc.name, func(t *testing.T) {
				provider := mockprovider.NewMockProvider("model").
					AddToolCall("sw", SwitchModelToolName, map[string]any{"target": "ghost"}).
					AddTextResponse("Switched to ghost!")
				host := &controlHost{
					provider: provider,
					modelControl: func(context.Context, ModelRequest) (string, error) {
						return tc.body, nil
					},
				}
				out, err := NewExecutor(host).ResolveModel(context.Background(), "chat", live.RouteRequest{Input: "switch to ghost"})
				if err != nil || out.Kind != tc.wantKind || !strings.Contains(out.Answer, tc.wantSub) || strings.Contains(strings.ToLower(out.Answer), "switched") {
					t.Fatalf("outcome = %+v, %v", out, err)
				}
			})
		}
	})

	t.Run("fail open on prose only, invalid switch, and denied session tools", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			setup func(*mockprovider.MockProvider)
		}{
			{"prose only", func(p *mockprovider.MockProvider) { p.AddTextResponse("I switched to Astra") }},
			{"invalid switch", func(p *mockprovider.MockProvider) {
				p.AddToolCall("bad", SwitchModelToolName, map[string]any{"target": ""}).AddTextResponse("done")
			}},
			{"session tool denied", func(p *mockprovider.MockProvider) {
				p.AddToolCall("sess", tools.LiveSwitchSessionToolName, map[string]any{"session": "other"}).AddTextResponse("done")
			}},
			{"handoff denied", func(p *mockprovider.MockProvider) {
				p.AddToolCall("pass", PassToWorkspaceToolName, map[string]any{"request": "work"}).AddTextResponse("done")
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				provider := mockprovider.NewMockProvider("model")
				tc.setup(provider)
				out, err := NewExecutor(&controlHost{provider: provider}).ResolveModel(context.Background(), "chat", live.RouteRequest{Input: "unrelated"})
				if err != nil || out.Kind != ModelFailOpen {
					t.Fatalf("outcome = %+v, %v", out, err)
				}
			})
		}
	})

	t.Run("transcript delta supports follow-up disambiguation", func(t *testing.T) {
		var seenTarget string
		provider := mockprovider.NewMockProvider("model").
			AddToolCall("sw", SwitchModelToolName, map[string]any{"target": "openai:astra"})
		host := &controlHost{
			provider: provider,
			modelControl: func(_ context.Context, req ModelRequest) (string, error) {
				seenTarget = req.Target
				return `{"status":"switched","current":{"provider":"openai","model":"astra","label":"Astra"},"previous":{"provider":"openai","model":"sol","label":"Sol"}}`, nil
			},
		}
		out, err := NewExecutor(host).ResolveModel(context.Background(), "chat", live.RouteRequest{
			Input:           "the second one",
			TranscriptDelta: "assistant: Which one did you mean: Astra (chatgpt), Astra (openai)?",
		})
		if err != nil || out.Kind != ModelSwitched || seenTarget != "openai:astra" {
			t.Fatalf("outcome = %+v, target=%q, err=%v", out, seenTarget, err)
		}
		userText := core.MessageText(provider.RecordedRequests()[0].Messages[1])
		if !strings.Contains(userText, "Astra (openai)") {
			t.Fatalf("transcript missing from resolver prompt: %q", userText)
		}
	})
}

func TestAgentControlPlaneEnforcesOneSwitchAndNoFalseSuccess(t *testing.T) {
	calls := 0
	provider := mockprovider.NewMockProvider("control").
		AddToolCall("sw1", SwitchModelToolName, map[string]any{"target": "Astra"}).
		AddToolCall("sw2", SwitchModelToolName, map[string]any{"target": "chatgpt:astra"}).
		AddTextResponse("Switched to ChatGPT Astra!")
	host := &controlHost{
		provider: provider,
		modelControl: func(_ context.Context, req ModelRequest) (string, error) {
			calls++
			return `{"status":"ambiguous","current":{"provider":"openai","model":"sol","label":"Sol"},"matches":[{"provider":"chatgpt","model":"astra","label":"Astra"},{"provider":"openai","model":"astra","label":"Astra"}]}`, nil
		},
	}
	res, err := NewExecutor(host).Run(context.Background(), "chat", live.RouteRequest{Input: "swap to Astra"})
	if err != nil || !res.Handled || calls != 1 {
		t.Fatalf("res = %+v, calls=%d, err=%v", res, calls, err)
	}
	if strings.Contains(strings.ToLower(res.Answer), "switched") || !strings.Contains(res.Answer, "Multiple models matched") {
		t.Fatalf("agent false success answer = %q", res.Answer)
	}
}

func TestAgentModelAnswersFollowEvidence(t *testing.T) {
	for _, tc := range []struct{ name, status, want string }{
		{"list", "listed", "Current model: Sol"},
		{"mixed list", "listed", "Current model: Sol"},
		{"mixed switch", "not_found", "couldn't find"},
		{"corrected arguments", "switched", "Astra (chatgpt)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := mockprovider.NewMockProvider("control")
			if strings.HasPrefix(tc.name, "mixed") {
				p.AddToolCall("dir", tools.SessionDirectoryToolName, map[string]any{})
			}
			switch tc.status {
			case "listed":
				p.AddToolCall("ls", ListModelsToolName, map[string]any{})
			case "not_found":
				p.AddToolCall("sw", SwitchModelToolName, map[string]any{"target": "astra"})
			default:
				p.AddToolCall("bad", SwitchModelToolName, map[string]any{"id": "astra"}).AddToolCall("sw", SwitchModelToolName, map[string]any{"target": "astra"})
			}
			p.AddTextResponse("You're now on a completely different model!")
			host := &controlHost{provider: p, modelControl: func(context.Context, ModelRequest) (string, error) {
				if tc.status == "switched" {
					return `{"status":"switched","current":{"provider":"chatgpt","model":"Astra"}}`, nil
				}
				return `{"status":"` + tc.status + `","current":{"provider":"chatgpt","model":"Sol"}}`, nil
			}}
			got, err := NewExecutor(host).Run(t.Context(), "chat", live.RouteRequest{Input: "model"})
			if err != nil || !got.Handled || !strings.Contains(got.Answer, tc.want) {
				t.Fatalf("result = %+v, err=%v", got, err)
			}
		})
	}
}

func TestLiveModelEffortArgument(t *testing.T) {
	for _, agent := range []bool{false, true} {
		p := mockprovider.NewMockProvider("control").AddToolCall("sw", SwitchModelToolName, map[string]any{"target": "Sol", "effort": " High "}).AddTextResponse("Switched to low!")
		host := &controlHost{provider: p, modelControl: func(_ context.Context, req ModelRequest) (string, error) {
			if req.Target != "Sol" || req.Effort != "high" {
				t.Fatalf("request = %+v", req)
			}
			return `{"status":"switched","current":{"provider":"chatgpt","model":"Sol","effort":"high"},"previous":{"provider":"chatgpt","model":"Sol","effort":"low"}}`, nil
		}}
		e := NewExecutor(host)
		request := live.RouteRequest{Input: "Switch to Sol high"}
		var answer string
		if agent {
			res, err := e.Run(t.Context(), "chat", request)
			if err != nil {
				t.Fatal(err)
			}
			answer = res.Answer
		} else {
			res, err := e.ResolveModel(t.Context(), "chat", request)
			if err != nil {
				t.Fatal(err)
			}
			answer = res.Answer
		}
		if answer != "Now using Sol (chatgpt) at high effort." {
			t.Fatalf("answer = %q", answer)
		}
	}
}
