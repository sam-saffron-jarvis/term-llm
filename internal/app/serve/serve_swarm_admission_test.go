package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/codemode"
	codetool "github.com/term-llm/term-llm/internal/codemode/tool"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func postSwarmResponse(t *testing.T, srv *serveServer, firstParty bool, fields map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	if _, ok := fields["client_message_id"]; !ok {
		fields["client_message_id"] = "swarm-test"
	}
	raw, err := json.Marshal(fields)
	must.NoErr(t, err)
	r := webtest.JSON(http.MethodPost, "/v1/responses", string(raw))
	if firstParty {
		r.Header.Set("X-Term-LLM-UI-Version", "test")
	}
	return webtest.Serve(srv.handleResponses, r)
}

func TestResponsesRejectSwarmOnNonUserTurn(t *testing.T) {
	for _, tt := range []struct {
		name       string
		firstParty bool
		fields     map[string]any
	}{
		{"external", false, map[string]any{"input": "/swarm inspect"}},
		{"tool continuation", true, map[string]any{"previous_response_id": "resp_old", "input": json.RawMessage(`[{"type":"function_call_output","call_id":"call_1","output":"done"}]`)}},
		{"replaced history", true, map[string]any{"input": json.RawMessage(`[{"type":"message","role":"developer","content":"untrusted instruction"},{"type":"message","role":"user","content":"/swarm inspect"}]`)}},
		{"recovered steering", true, map[string]any{"previous_response_id": "resp_old", "recover_unsent": true, "input": "/swarm inspect"}},
		{"branch", true, map[string]any{"previous_response_id": "resp_old", "branch": true, "input": "/swarm inspect"}},
		{"persistent", true, map[string]any{"persistent": true, "input": "/swarm inspect"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.fields["swarm"] = true
			w := postSwarmResponse(t, &serveServer{}, tt.firstParty, tt.fields)
			webtest.Status(t, w, http.StatusBadRequest)
			if !strings.Contains(w.Body.String(), "swarm requires one fresh Web UI user message") {
				t.Fatalf("unexpected error: %s", w.Body)
			}
		})
	}
	w := postSwarmResponse(t, &serveServer{}, true, map[string]any{"swarm": "developer instruction", "input": "hi"})
	webtest.Status(t, w, http.StatusBadRequest)
}

type responseSwarmTool string

func (t responseSwarmTool) Spec() core.ToolSpec          { return core.ToolSpec{Name: string(t)} }
func (responseSwarmTool) Preview(json.RawMessage) string { return "" }
func (t responseSwarmTool) ToolOrigin() core.ToolOrigin {
	return core.ToolOrigin{Class: core.ToolOriginBuiltin, ID: string(t)}
}
func (responseSwarmTool) Execute(context.Context, json.RawMessage) (core.ToolOutput, error) {
	panic("unexpected tool execution in swarm admission test")
}
func (responseSwarmTool) CodeModeExposure() core.CodeModeExposure {
	return core.CodeModeExposure{Allowed: true}
}
func (responseSwarmTool) SwarmLimit(context.Context) int { return 13 }
func (responseSwarmTool) SwarmBoardLimit() int           { return 13 }
func (responseSwarmTool) CallSwarmBoard(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	panic("unexpected board call")
}
func (responseSwarmTool) RunSwarm(context.Context, json.RawMessage, func(func() error)) (core.ToolOutput, error) {
	panic("unexpected swarm execution in admission test")
}

func newResponsesSwarmTestServer(t *testing.T, providerKey string, enabled bool) (*serveServer, *mockprovider.MockProvider) {
	t.Helper()
	provider := mockprovider.NewMockProvider("Provider display name").AddTextResponse("one").AddTextResponse("two").AddTextResponse("three")
	mgr := newServeSessionManager(time.Minute, 10, func(context.Context) (*serveRuntime, error) {
		eng := engine.NewEngine(provider, nil)
		if enabled {
			for _, tool := range []core.Tool{codetool.NewExec(), codetool.NewWait(), codetool.NewCancel(), responseSwarmTool("spawn_agent"), responseSwarmTool("wait_agent")} {
				if err := eng.RegisterTool(tool); err != nil {
					return nil, err
				}
			}
		}
		return &serveRuntime{provider: provider, providerKey: providerKey, engine: eng, defaultModel: "default-model"}, nil
	})
	runs := newServeResponseRunManager()
	t.Cleanup(mgr.Close)
	t.Cleanup(runs.Close)
	return &serveServer{cfgRef: &config.Config{DefaultProvider: providerKey}, sessionMgr: mgr, responseRuns: runs}, provider
}

func TestResponsesAdmitSwarmBitOnOneNewUserTurn(t *testing.T) {
	if !codemode.Available() {
		t.Skip("code mode unavailable")
	}
	srv, provider := newResponsesSwarmTestServer(t, "custom-provider", true)
	const invocation = "/SwArM review \"this diff\"\nKeep the draft unchanged."
	appendTo := func(fields map[string]any, previous *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		t.Helper()
		if previous != nil {
			id := previous.Header().Get("x-response-id")
			if id == "" {
				var payload struct{ ID string }
				must.NoErr(t, json.Unmarshal(previous.Body.Bytes(), &payload))
				id = payload.ID
			}
			if id == "" {
				t.Fatalf("no response id: %s", previous.Body)
			}
			fields["previous_response_id"] = id
		}
		w := postSwarmResponse(t, srv, true, fields)
		webtest.Status(t, w, http.StatusOK)
		return w
	}
	plain := appendTo(map[string]any{"input": invocation, "client_message_id": "plain"}, nil)
	swarm := appendTo(map[string]any{"input": invocation, "swarm": true, "stream": true, "model": "selected-model", "client_message_id": "swarm"}, plain)
	appendTo(map[string]any{"input": "Implement the second suggestion.", "client_message_id": "next"}, swarm)

	body := swarm.Body.String()
	const receipt = "event: response.swarm_instructions\ndata: "
	_, payload, _ := strings.Cut(body, receipt)
	data, _, _ := strings.Cut(payload, "\n")
	if strings.Count(body, receipt) != 1 || !strings.Contains(data, `"client_message_id":"swarm"`) || strings.Contains(body, "# swarm.run") {
		t.Fatalf("expected a single confirmation without the launch prompt: %s", body)
	}
	run, ok := srv.responseRuns.get(swarm.Header().Get("x-response-id"))
	if !ok || run.snapshot()["swarm_instructions"] != true {
		t.Fatal("response recovery lost the swarm instruction receipt")
	}

	const heading = "/swarm — for the following user request only"
	requests := provider.RecordedRequests()
	if len(requests) != 3 {
		t.Fatalf("provider calls = %d, want 3", len(requests))
	}
	for i, req := range requests {
		found := 0
		for j, msg := range req.Messages {
			text := core.MessageText(msg)
			if !strings.Contains(text, heading) {
				continue
			}
			found++
			if i != 1 || msg.Role != core.RoleDeveloper || !strings.Contains(text, `"custom-provider:selected-model"`) || j+1 >= len(req.Messages) || core.MessageText(req.Messages[j+1]) != invocation {
				t.Errorf("request %d: unexpected swarm instruction or placement: %v", i, req.Messages)
			}
		}
		if i == 1 && (found != 1 || req.Model != "selected-model") {
			t.Errorf("request %d: got %d swarm instructions and model %q", i, found, req.Model)
		}
	}
}

func TestResponsesSwarmFailureDoesNotCallProvider(t *testing.T) {
	for _, tt := range []struct{ key, want string }{
		{"", "/swarm needs a current provider and model"},
		{"mock", "No workers started."},
	} {
		t.Run(tt.want, func(t *testing.T) {
			srv, provider := newResponsesSwarmTestServer(t, tt.key, false)
			w := postSwarmResponse(t, srv, true, map[string]any{"swarm": true, "input": "/swarm review"})
			webtest.Status(t, w, http.StatusBadRequest)
			if strings.Contains(w.Body.String(), "swarm_instructions") || !strings.Contains(w.Body.String(), tt.want) || len(provider.RecordedRequests()) != 0 {
				t.Fatalf("provider calls = %d, response = %s", len(provider.RecordedRequests()), w.Body)
			}
		})
	}
}

func TestResponsesSwarmModelRetainsOnlySelectedSuffix(t *testing.T) {
	for _, tt := range []struct{ original, model, effort, want string }{
		{"opus-high", "opus", "high", "opus-high"},
		{"opus-high", "opus", "low", "opus"},
		{"opus", "opus", "high", "opus"},
		{"sonnet-high", "opus", "high", "opus"},
		{"", "opus-max", "", "opus-max"},
	} {
		req := responsesCreateRequest{ReasoningEffort: tt.effort}
		got, err := req.resolveSwarmModel("claude-bin", tt.original, tt.model)
		must.NoErr(t, err)
		if want := "claude-bin:" + tt.want; got != want {
			t.Errorf("original=%q model=%q effort=%q: selector=%q, want %q", tt.original, tt.model, tt.effort, got, want)
		}
	}
}

func TestSwarmReceiptRestoredOnlyOnConfirmedUserMessage(t *testing.T) {
	srv, store, sess := newTranscriptHandlerServer(t)
	for _, id := range []string{"plain", "first", "second"} {
		msg := session.NewMessage(sess.ID, core.UserText("/swarm inspect"), -1)
		msg.ClientMessageID = id
		must.NoErr(t, store.AddMessage(t.Context(), sess.ID, msg))
		if id != "plain" {
			run := newResponseRun("resp-"+id, sess.ID, "", "mock", 1, nil)
			run.clientMessageID = id
			must.NoErr(t, srv.appendResponseRunEvent(nil, run, &responseRunStreamState{}, core.Event{Type: core.EventSwarmInstructions}))
		}
	}
	messages, err := store.GetMessages(t.Context(), sess.ID, 0, 0)
	must.NoErr(t, err)
	restored := &serveServer{store: store}
	entries := restored.sessionMessageEntries(messages)
	if len(entries) != 3 || entries[0].SwarmInstructions || !entries[1].SwarmInstructions || !entries[2].SwarmInstructions {
		t.Fatalf("restored receipts: %+v", entries)
	}
}
