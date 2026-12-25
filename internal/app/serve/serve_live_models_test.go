package serve

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/livecontrol"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/live"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func liveModelHarness(t *testing.T) *voiceNewSessionHarness {
	t.Helper()
	clearProviderCredentialEnv(t)
	h := newVoiceNewSessionHarness(t, "model-test")
	t.Cleanup(h.server.sessionMgr.Close)
	h.server.projectsEnabled = false
	h.record.delegationMode = liveDelegationModeServer
	h.server.cfgRef.DefaultProvider = "openai"
	h.server.cfgRef.Providers = map[string]config.ProviderConfig{"openai": {Type: "openai", APIKey: "sk-test", Model: "sol", Models: []string{"sol", "astra", "luna"}, AllowedModels: []string{"sol", "astra", "luna"}}}
	h.server.providerCreds.Detect = func(name string) bool { return name == "openai" }
	h.conversation(t, &session.Session{ID: "model-test", Provider: "openai", ProviderKey: "openai", Model: "sol", Mode: session.ModeChat, Origin: session.OriginWeb})
	addDirectoryMessage(t, h.store, "model-test", "remember this")
	h.server.agentRuntimeFactory = func(_ context.Context, req serveRuntimeRequest) (*serveRuntime, error) {
		model := req.Model
		if model == "" {
			model = "sol"
		}
		p := mockprovider.NewMockProvider("openai").AddTextResponse("OK")
		return &serveRuntime{provider: p, providerKey: "openai", defaultModel: model, engine: engine.NewEngine(p, nil), store: h.store}, nil
	}
	return h
}

func controlModel(t *testing.T, h *voiceNewSessionHarness, target string) livecontrol.ModelResult {
	t.Helper()
	return controlModelEffort(t, h, target, "")
}

func controlModelEffort(t *testing.T, h *voiceNewSessionHarness, target, effort string) livecontrol.ModelResult {
	t.Helper()
	raw, err := h.server.liveModelControl(t.Context(), h.record, "model-test", livecontrol.ModelRequest{Target: target, Effort: effort})
	must.NoErr(t, err)
	var result livecontrol.ModelResult
	must.NoErr(t, json.Unmarshal([]byte(raw), &result))
	return result
}

func TestLiveModelSwitchReachesNextDelegation(t *testing.T) {
	h := liveModelHarness(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if got := controlModel(t, h, ""); got.Current.Model != "sol" || len(got.Matches) == 0 {
		t.Fatalf("list = %+v", got)
	}
	if got := controlModel(t, h, "openai:astra"); got.Status != "switched" || got.Current.Model != "astra" || got.Previous.Model != "sol" {
		t.Fatalf("switch = %+v", got)
	}
	sess, err := h.store.Get(ctx, "model-test")
	must.NoErr(t, err)
	if sess.Model != "astra" || sess.MessageCount != 1 {
		t.Fatalf("model=%s messages=%d", sess.Model, sess.MessageCount)
	}
	if events := h.record.events; len(events) != 1 || events[0].Type != "live.model_changed" || events[0].Data["model"] != "astra" {
		t.Fatalf("events = %#v", events)
	}
	rt, ok := h.server.sessionMgr.Get("model-test")
	if !ok || len(rt.history) != 1 {
		t.Fatal("lost chat history")
	}
	p := rt.provider.(*mockprovider.MockProvider)
	d := serveLiveDelegator{server: h.server, live: h.record}
	must.NoErr(t, d.Run(ctx, live.DelegationRequest{Input: "what did I say?"}, func(live.DelegationChunk) {}))
	requests := p.RecordedRequests()
	if len(requests) != 1 || requests[0].Model != "astra" {
		t.Fatal("delegation did not use selected model")
	}
}

func TestLiveModelSwitchGuards(t *testing.T) {
	h := liveModelHarness(t)
	ctx := t.Context()
	if got := controlModel(t, h, "missing-model"); got.Status != "not_found" {
		t.Fatalf("missing = %+v", got)
	}
	if got := controlModel(t, h, "astra"); got.Status != "switched" {
		t.Fatalf("exact = %+v", got)
	}
	if got := controlModelEffort(t, h, "auto", "high"); got.Status != "unavailable" || !strings.Contains(got.Reason, "auto first") {
		t.Fatalf("auto with effort = %+v", got)
	}
	if got := controlModel(t, h, "auto"); got.Status != "switched" || got.Current.Model != "sol" {
		t.Fatalf("auto = %+v", got)
	}
	old, release, err := h.server.sessionMgr.lockIdleMetadataMutation("model-test")
	must.NoErr(t, err)
	defer release()
	got := controlModel(t, h, "astra")
	release()
	if got.Status != "unavailable" || !strings.Contains(got.Reason, "busy") {
		t.Fatalf("busy = %+v", got)
	}
	h.server.agentRuntimeFactory = func(context.Context, serveRuntimeRequest) (*serveRuntime, error) {
		return nil, errors.New("private configuration error")
	}
	if got := controlModel(t, h, "astra"); got.Status != "unavailable" || strings.Contains(got.Reason, "private") {
		t.Fatalf("failed = %+v", got)
	}
	for _, bad := range []string{"other", ""} {
		if _, err := h.server.liveModelControl(ctx, h.record, bad, livecontrol.ModelRequest{Target: "astra"}); err == nil {
			t.Fatal("stale binding accepted")
		}
	}
	h.server.cfgRef.Live.ControlPlane = config.LiveControlPlaneOff
	if _, err := h.server.liveModelControl(ctx, h.record, "model-test", livecontrol.ModelRequest{Target: "astra"}); err == nil {
		t.Fatal("disabled controls accepted")
	}
	sess, err := h.store.Get(ctx, "model-test")
	must.NoErr(t, err)
	if rt, _ := h.server.sessionMgr.Get("model-test"); rt != old || sess.Model != "sol" || len(h.record.events) != 2 {
		t.Fatal("failed switch changed session")
	}
}

func TestLiveModelRebindDuringPreparation(t *testing.T) {
	h := liveModelHarness(t)
	factory := h.server.agentRuntimeFactory
	h.server.agentRuntimeFactory = func(ctx context.Context, req serveRuntimeRequest) (*serveRuntime, error) {
		if req.swapCandidate {
			_, err := h.server.rebindLiveSession(h.record, liveSwitchTarget{SessionID: "elsewhere"})
			must.NoErr(t, err)
		}
		return factory(ctx, req)
	}
	if got := controlModel(t, h, "astra"); got.Status != "unavailable" {
		t.Fatalf("late switch = %+v", got)
	}
	sess, err := h.store.Get(t.Context(), "model-test")
	must.NoErr(t, err)
	if rt, _ := h.server.sessionMgr.Get("model-test"); rt.defaultModel != "sol" || sess.Model != "sol" {
		t.Fatal("switch committed after rebind")
	}
}

type failLiveModelUpdate struct{ session.Store }

func (failLiveModelUpdate) Update(context.Context, *session.Session) error {
	return errors.New("store write failed")
}

func TestLiveModelPersistenceFailure(t *testing.T) {
	h := liveModelHarness(t)
	old, _, err := h.server.runtimeForRequest(t.Context(), "model-test")
	must.NoErr(t, err)
	h.server.store = failLiveModelUpdate{h.store}
	if got := controlModel(t, h, "astra"); got.Status != "unavailable" {
		t.Fatalf("failed store = %+v", got)
	}
	if rt, _ := h.server.sessionMgr.Get("model-test"); rt != old || len(h.record.events) != 0 {
		t.Fatal("published an uncommitted model")
	}
}

func TestLiveModelAndEffort(t *testing.T) {
	for _, tc := range []struct{ name, change, want string }{
		{"combined", "", "high"}, {"effort only", "low", "low"}, {"reset effort", "default", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := liveModelHarness(t)
			pc := h.server.cfgRef.Providers["openai"]
			pc.ModelConfigs = []config.ProviderModelConfig{{ID: "astra", ReasoningEfforts: []string{"low", "high"}}}
			h.server.cfgRef.Providers["openai"] = pc
			if got := controlModelEffort(t, h, "openai:astra", "high"); got.Status != "switched" || got.Current.Effort != "high" {
				t.Fatalf("combined = %+v", got)
			}
			rt, _ := h.server.sessionMgr.Get("model-test")
			if tc.change != "" {
				if got := controlModelEffort(t, h, "current", tc.change); got.Status != "switched" || got.Previous.Effort != "high" || got.Current.Effort != tc.want {
					t.Fatalf("effort = %+v", got)
				}
				if after, _ := h.server.sessionMgr.Get("model-test"); after != rt {
					t.Fatal("effort-only change replaced runtime")
				}
			}
			if got := controlModel(t, h, ""); got.Current.Model != "astra" || got.Current.Effort != tc.want {
				t.Fatalf("selection = %+v", got)
			}
			if event := h.record.events[len(h.record.events)-1]; event.Data["effort"] != tc.want || event.Data["model"] != "astra" {
				t.Fatalf("picker event = %+v", event)
			}
			p := rt.provider.(*mockprovider.MockProvider)
			d := serveLiveDelegator{server: h.server, live: h.record}
			must.NoErr(t, d.Run(t.Context(), live.DelegationRequest{Input: "hello"}, func(live.DelegationChunk) {}))
			reqs := p.RecordedRequests()
			if len(reqs) != 1 || reqs[0].Model != "astra" || reqs[0].ReasoningEffort != tc.want {
				t.Fatalf("expected astra at %q, got %v", tc.want, reqs)
			}
		})
	}
}

func TestLiveModelRejectsUnsupportedEffortAtomically(t *testing.T) {
	h := liveModelHarness(t)
	pc := h.server.cfgRef.Providers["openai"]
	pc.ModelConfigs = []config.ProviderModelConfig{{ID: "astra", ReasoningEfforts: []string{"low", "high"}}}
	h.server.cfgRef.Providers["openai"] = pc
	got := controlModelEffort(t, h, "astra", "max")
	if got.Status != "unavailable" || !strings.Contains(got.Reason, "low, high") {
		t.Fatalf("unsupported = %+v", got)
	}
	sess, err := h.store.Get(t.Context(), "model-test")
	must.NoErr(t, err)
	if sess.Model != "sol" || sess.ReasoningEffort != "" || len(h.record.events) != 0 {
		t.Fatal("invalid effort partially changed session")
	}
}

func TestLiveModelDefaultEffortOverridesOldRuntimeSuffix(t *testing.T) {
	h := liveModelHarness(t)
	ctx := t.Context()
	rt, _, err := h.server.runtimeForRequest(ctx, "model-test")
	must.NoErr(t, err)
	rt.defaultModel = "gpt-5.4-medium"
	sess, err := h.store.Get(ctx, "model-test")
	must.NoErr(t, err)
	sess.Model, sess.ReasoningEffort = "gpt-5.4", ""
	must.NoErr(t, h.store.Update(ctx, sess))
	d := serveLiveDelegator{server: h.server, live: h.record}
	must.NoErr(t, d.Run(ctx, live.DelegationRequest{Input: "hello"}, func(live.DelegationChunk) {}))
	got := rt.provider.(*mockprovider.MockProvider).RecordedRequests()
	if len(got) != 1 || got[0].Model != "gpt-5.4" || got[0].ReasoningEffort != "" {
		t.Fatalf("default effort lost: %+v", got)
	}
}
