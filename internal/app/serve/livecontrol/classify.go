package livecontrol

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/live"
	liveclassify "github.com/term-llm/term-llm/internal/live/classify"
	"github.com/term-llm/term-llm/internal/tools"
)

const (
	liveDecisionErrorRouterUnavailable = "router_unavailable"
	liveDecisionErrorUnboundSession    = "unbound_session"
	DecisionErrorProvider              = "provider_error"
	liveDecisionErrorClassifyTimeout   = "classify_timeout"
	DecisionErrorClassifyInvalid       = "classify_invalid_answer"
	liveDecisionErrorStatus            = "status_error"
	liveDecisionErrorNewSession        = "new_session_error"
	DecisionErrorResolver              = "resolver_error"
)

const ClassifyMaxWords = 40

// ClassifyHost supplies bounded state and call-scoped effects. Kernel-specific
// locking, admission, and durable session creation remain with the host.
type ClassifyHost interface {
	Available() bool
	Touch()
	BoundSession() string
	LiveID() string
	LiveConfig() config.LiveConfig
	ClassifyState(context.Context, string, live.RouteRequest) liveclassify.State
	ClassifyStatus(context.Context) (string, error)
	NewSession(context.Context, tools.LiveNewSessionRequest) (tools.LiveNewSessionResult, error)
}

// NewClassifyRouter constructs a fail-open router. Resolver is installed lazily
// by the host only when a switch label needs the restricted second-stage agent.
func NewClassifyRouter(host ClassifyHost, classifier Classifier, decisions DecisionLogger) *ClassifyRouter {
	return &ClassifyRouter{host: host, Classifier: classifier, Decisions: decisions}
}

// Classifier returns a bounded intent decision for one spoken request.
type Classifier interface {
	Classify(context.Context, liveclassify.State) (liveclassify.Decision, error)
}

// DecisionLogger queues diagnostics without holding up voice routing.
type DecisionLogger interface {
	Enqueue(liveclassify.DecisionRecord) bool
}

// ClassifyRouter is the low-latency live.Router. Every internal failure
// returns the original request to the session lane; only an evidence-backed
// Phase 1 action consumes it.
type ClassifyRouter struct {
	host       ClassifyHost
	Classifier Classifier
	Decisions  DecisionLogger

	// Resolver is deliberately a lazy factory. Non-switch labels never construct
	// an engine with mutating bindings.
	Resolver func() func(context.Context, string, live.RouteRequest) (SwitchOutcome, error)
	// ModelResolver is deliberately a lazy factory. Non-model labels never
	// construct an engine with model-switching bindings.
	ModelResolver func() func(context.Context, string, live.RouteRequest) (ModelOutcome, error)
}

func (r *ClassifyRouter) Route(ctx context.Context, request live.RouteRequest) (result live.RouteResult, err error) {
	started := time.Now()
	var routeFailure string
	record := liveclassify.DecisionRecord{CreatedAt: started.UTC(), GatedLabel: liveclassify.IntentSteer, ActedLabel: liveclassify.IntentSteer}
	cfg := config.LiveClassifyConfig{}
	state := liveclassify.State{Message: request.Input, TranscriptDelta: request.TranscriptDelta}
	defer func() {
		record.Latency = time.Since(started)
		record.Error = routeFailure
		if cfg.LogDecisions && r != nil && r.Decisions != nil {
			if !cfg.LogState {
				record.StateJSON = nil
			}
			r.Decisions.Enqueue(record)
		}
	}()

	failOpen := func(category string, failure error) (live.RouteResult, error) {
		if failure != nil {
			routeFailure = category
		}
		return live.RouteResult{Input: request.Input}, nil
	}
	if r == nil || r.host == nil || !r.host.Available() {
		return failOpen(liveDecisionErrorRouterUnavailable, fmt.Errorf("live classify router is unavailable"))
	}
	r.host.Touch()
	sessionID := r.host.BoundSession()
	record.LiveID, record.BoundSession = r.host.LiveID(), sessionID
	cfg = r.host.LiveConfig().Classify
	if sessionID == "" {
		return failOpen(liveDecisionErrorUnboundSession, fmt.Errorf("live classify call is not bound to a chat session"))
	}
	if len(strings.Fields(request.Input)) > ClassifyMaxWords {
		record.ResolverOutcome = "skipped_length"
		if boundedState, marshalErr := liveclassify.MarshalState(state); marshalErr == nil {
			record.StateJSON = boundedState
		}
		return live.RouteResult{Input: request.Input}, nil
	}
	state = r.host.ClassifyState(ctx, sessionID, request)
	boundedState, err := liveclassify.MarshalState(state)
	if err == nil {
		record.StateJSON = boundedState
	}
	if r.Classifier == nil {
		return failOpen(DecisionErrorProvider, fmt.Errorf("live classify provider is unavailable"))
	}
	decision, err := r.Classifier.Classify(ctx, state)
	if len(decision.BoundedStateJSON) > 0 {
		record.StateJSON = decision.BoundedStateJSON
	}
	record.Probabilities = decision.Probabilities
	if err != nil {
		return failOpen(liveClassifyErrorCategory(err), err)
	}
	gated := liveclassify.Gate(decision, liveclassify.GateConfig{
		Status: cfg.MinConfidence.Status, NewSession: cfg.MinConfidence.NewSession,
		SwitchSession: cfg.MinConfidence.SwitchSession, SteerNow: cfg.MinConfidence.SteerNow, Side: cfg.MinConfidence.Side,
	})
	record.GatedLabel = gated
	result, failure := r.act(ctx, gated, sessionID, request, &record)
	if failure != "" {
		routeFailure = failure
	}
	return result, nil
}

// act performs the host action for a gated label. It returns the route result
// and, when the action failed and the request fell open, the bounded error
// category to log. Steer never acts: the original input passes through
// untouched.
func (r *ClassifyRouter) act(ctx context.Context, gated string, sessionID string, request live.RouteRequest, record *liveclassify.DecisionRecord) (live.RouteResult, string) {
	passThrough := live.RouteResult{Input: request.Input}
	if gated == liveclassify.IntentSteer {
		return passThrough, ""
	}
	switch gated {
	case liveclassify.IntentStatus:
		answer, err := r.host.ClassifyStatus(ctx)
		if err != nil {
			return passThrough, liveDecisionErrorStatus
		}
		record.ActedLabel = gated
		return live.RouteResult{Handled: true, Answer: answer}, ""
	case liveclassify.IntentNewSession:
		created, err := r.host.NewSession(ctx, tools.LiveNewSessionRequest{})
		if err != nil {
			return passThrough, liveDecisionErrorNewSession
		}
		record.ActedLabel = gated
		answer := "Started a new conversation and moved the call to it."
		if created.SessionNumber > 0 {
			answer = fmt.Sprintf("Started a new conversation and moved the call to session #%d.", created.SessionNumber)
		}
		return live.RouteResult{Handled: true, Answer: answer}, ""
	case liveclassify.IntentSwitchSession:
		if r.Resolver == nil {
			return passThrough, DecisionErrorResolver
		}
		outcome, err := r.Resolver()(ctx, sessionID, request)
		record.ResolverOutcome = string(outcome.Kind)
		if err != nil {
			return passThrough, DecisionErrorResolver
		}
		switch outcome.Kind {
		case SwitchSucceeded, SwitchRefused, SwitchAmbiguous:
			record.ActedLabel = gated
			return live.RouteResult{Handled: true, Answer: outcome.Answer}, ""
		default:
			return passThrough, ""
		}
	case liveclassify.IntentModelControl:
		if r.ModelResolver == nil {
			return passThrough, DecisionErrorResolver
		}
		outcome, err := r.ModelResolver()(ctx, sessionID, request)
		record.ResolverOutcome = string(outcome.Kind)
		if err != nil {
			return passThrough, DecisionErrorResolver
		}
		switch outcome.Kind {
		case ModelSwitched, ModelListed, ModelAmbiguous, ModelNotFound, ModelUnavailable:
			record.ActedLabel = gated
			return live.RouteResult{Handled: true, Answer: outcome.Answer}, ""
		default:
			return passThrough, ""
		}
	default:
		return passThrough, ""
	}
}

func liveClassifyErrorCategory(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return liveDecisionErrorClassifyTimeout
	case errors.Is(err, liveclassify.ErrInvalidAnswer):
		return DecisionErrorClassifyInvalid
	default:
		return DecisionErrorProvider
	}
}
