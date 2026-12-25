package livecontrol

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/live"
	liveclassify "github.com/term-llm/term-llm/internal/live/classify"
	"github.com/term-llm/term-llm/internal/tools"
)

type classifyHost struct {
	available  bool
	bound      string
	touched    bool
	stateReads int
	newSession bool
	statusErr  error
}

func (h *classifyHost) Available() bool      { return h.available }
func (h *classifyHost) Touch()               { h.touched = true }
func (h *classifyHost) BoundSession() string { return h.bound }
func (h *classifyHost) LiveID() string       { return "call" }
func (h *classifyHost) LiveConfig() config.LiveConfig {
	return config.LiveConfig{Classify: config.LiveClassifyConfig{MinConfidence: config.LiveClassifyMinConfidence{Status: 0.7, NewSession: 0.7, SwitchSession: 0.7}}}
}
func (h *classifyHost) ClassifyState(_ context.Context, _ string, request live.RouteRequest) liveclassify.State {
	h.stateReads++
	return liveclassify.State{Message: request.Input, TranscriptDelta: request.TranscriptDelta}
}
func (h *classifyHost) ClassifyStatus(context.Context) (string, error) {
	return "Nothing is running right now.", h.statusErr
}
func (h *classifyHost) NewSession(context.Context, tools.LiveNewSessionRequest) (tools.LiveNewSessionResult, error) {
	h.newSession = true
	return tools.LiveNewSessionResult{SessionNumber: 42}, nil
}

type classifierFunc func(context.Context, liveclassify.State) (liveclassify.Decision, error)

func (f classifierFunc) Classify(ctx context.Context, state liveclassify.State) (liveclassify.Decision, error) {
	return f(ctx, state)
}

func TestClassifyRouterHostUnavailableAndLongRequestsFailOpen(t *testing.T) {
	for _, tc := range []struct {
		name, bound, input string
		available          bool
		wantTouch          bool
	}{
		{name: "unavailable", input: "work"},
		{name: "unbound", available: true, input: "work", wantTouch: true},
		{name: "long", available: true, bound: "chat", input: strings.Repeat("work ", ClassifyMaxWords+1), wantTouch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := &classifyHost{available: tc.available, bound: tc.bound}
			router := NewClassifyRouter(host, classifierFunc(func(context.Context, liveclassify.State) (liveclassify.Decision, error) {
				t.Fatal("request reached classifier")
				return liveclassify.Decision{}, nil
			}), nil)
			result, err := router.Route(context.Background(), live.RouteRequest{Input: tc.input})
			if err != nil || result.Handled || result.Input != tc.input || host.touched != tc.wantTouch || host.stateReads != 0 {
				t.Fatalf("result = %+v, %v, host = %+v", result, err, host)
			}
		})
	}
	var absent *ClassifyRouter
	if result, err := absent.Route(context.Background(), live.RouteRequest{Input: "work"}); err != nil || result.Input != "work" {
		t.Fatalf("nil router = %+v, %v", result, err)
	}
}

func TestClassifyRouterUsesHostEffectsAndLazyResolver(t *testing.T) {
	for _, label := range []string{liveclassify.IntentStatus, liveclassify.IntentNewSession, liveclassify.IntentSwitchSession, liveclassify.IntentModelControl} {
		t.Run(label, func(t *testing.T) {
			host := &classifyHost{available: true, bound: "chat"}
			router := NewClassifyRouter(host, classifierFunc(func(_ context.Context, state liveclassify.State) (liveclassify.Decision, error) {
				if state.Message != "spoken request" {
					t.Fatalf("state = %+v", state)
				}
				return liveclassify.Decision{Intent: label, Probabilities: map[string]float64{label: 0.99}}, nil
			}), nil)
			resolved := false
			router.Resolver = func() func(context.Context, string, live.RouteRequest) (SwitchOutcome, error) {
				resolved = true
				return func(_ context.Context, id string, request live.RouteRequest) (SwitchOutcome, error) {
					if id != "chat" || request.Input != "spoken request" {
						t.Fatalf("resolver arguments = %q, %+v", id, request)
					}
					return SwitchOutcome{Kind: SwitchSucceeded, Answer: "Switched."}, nil
				}
			}
			modelResolved := false
			router.ModelResolver = func() func(context.Context, string, live.RouteRequest) (ModelOutcome, error) {
				modelResolved = true
				return func(_ context.Context, id string, request live.RouteRequest) (ModelOutcome, error) {
					if id != "chat" || request.Input != "spoken request" {
						t.Fatalf("model resolver arguments = %q, %+v", id, request)
					}
					return ModelOutcome{Kind: ModelSwitched, Answer: "Switched the chat model to Astra (openai)."}, nil
				}
			}
			result, err := router.Route(context.Background(), live.RouteRequest{Input: "spoken request"})
			if err != nil || !result.Handled || result.Answer == "" || !host.touched || host.stateReads != 1 {
				t.Fatalf("result = %+v, %v, host = %+v", result, err, host)
			}
			if resolved != (label == liveclassify.IntentSwitchSession) || modelResolved != (label == liveclassify.IntentModelControl) || host.newSession != (label == liveclassify.IntentNewSession) {
				t.Fatalf("wrong host effect: resolver=%v modelResolver=%v newSession=%v", resolved, modelResolved, host.newSession)
			}
		})
	}
}

func TestClassifyRouterStatusFailurePreservesOriginalRequest(t *testing.T) {
	host := &classifyHost{available: true, bound: "chat", statusErr: errors.New("store unavailable")}
	router := NewClassifyRouter(host, classifierFunc(func(context.Context, liveclassify.State) (liveclassify.Decision, error) {
		return liveclassify.Decision{Intent: liveclassify.IntentStatus, Probabilities: map[string]float64{liveclassify.IntentStatus: 0.99}}, nil
	}), nil)
	result, err := router.Route(context.Background(), live.RouteRequest{Input: "original request"})
	if err != nil || result.Handled || result.Input != "original request" {
		t.Fatalf("result = %+v, %v", result, err)
	}
}
