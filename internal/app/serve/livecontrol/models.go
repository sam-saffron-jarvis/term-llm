package livecontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/term-llm/term-llm/internal/app/serve/modelcatalog"
	"github.com/term-llm/term-llm/internal/live"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/tools"
)

const (
	ListModelsToolName  = "list_models"
	SwitchModelToolName = "switch_model"
)

const liveModelResolverSystemPrompt = `Resolve one spoken request about this chat session's model using only list_models and switch_model.
- Use list_models to check the current model or list/search models; never call switch_model unless the user explicitly asks to change or reset the model (or picks from models just listed in the recent conversation, like "the second one").
- If asked only which model is active, reply with only the current model in one short sentence without listing other options.
- For an explicit switch, call switch_model once directly with the exact target the user spoke (e.g. "Astra" or "auto")—never invent a provider:model prefix, never list first, and never retry after ambiguous, not_found, or unavailable. Only use "provider:model" when the user named that provider or picked an already-listed choice.
- Never claim a switch unless switch_model returned status "switched". For non-model requests, call no tools.`

type LiveModelControlFunc func(ctx context.Context, target, query, provider string) (string, error)

type liveModelKey struct{}
type liveModelBinding struct {
	sessionID string
	control   LiveModelControlFunc
}

func ContextWithLiveModels(ctx context.Context, sessionID string, control LiveModelControlFunc) context.Context {
	return context.WithValue(ctx, liveModelKey{}, liveModelBinding{sessionID, control})
}

func liveModelAuthority(ctx context.Context) (LiveModelControlFunc, error) {
	b, ok := ctx.Value(liveModelKey{}).(liveModelBinding)
	if !ok || b.control == nil || b.sessionID == "" || b.sessionID != core.SessionIDFromContext(ctx) {
		return nil, tools.NewToolError(tools.ErrPermissionDenied, "live model controls require originating live control authority")
	}
	return b.control, nil
}

func runLiveModelTool(ctx context.Context, args json.RawMessage, dst any, allowEmpty bool, name string, call func(LiveModelControlFunc) (string, error)) (core.ToolOutput, error) {
	fn, err := liveModelAuthority(ctx)
	if err != nil {
		return core.ToolOutput{}, err
	}
	if trimmed := bytes.TrimSpace(args); len(trimmed) > 0 || !allowEmpty {
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return core.ToolOutput{}, tools.NewToolErrorf(tools.ErrInvalidParams, "invalid %s arguments: JSON object required", name)
		}
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(dst); err != nil {
			return core.ToolOutput{}, tools.NewToolErrorf(tools.ErrInvalidParams, "invalid %s arguments: %v", name, err)
		}
		if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			return core.ToolOutput{}, tools.NewToolErrorf(tools.ErrInvalidParams, "invalid %s arguments: trailing tokens", name)
		}
	}
	raw, err := call(fn)
	if err != nil {
		var te *tools.ToolError
		if errors.As(err, &te) {
			return core.ToolOutput{}, err
		}
		return core.ToolOutput{}, fmt.Errorf("%s: %w", name, err)
	}
	return core.TextOutput(raw), nil
}

type ListModelsTool struct{}

func (*ListModelsTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        ListModelsToolName,
		Description: "List or search models available for this chat session and report the current model. Never changes the model.",
		Schema: map[string]any{
			"type": "object", "additionalProperties": false,
			"properties": map[string]any{
				"query":    map[string]any{"type": "string", "description": "Optional search filter."},
				"provider": map[string]any{"type": "string", "description": "Optional provider filter."},
			},
		},
	}
}

func (*ListModelsTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	var p struct{ Query, Provider string }
	return runLiveModelTool(ctx, args, &p, true, ListModelsToolName, func(fn LiveModelControlFunc) (string, error) {
		return fn(ctx, "", strings.TrimSpace(p.Query), strings.TrimSpace(p.Provider))
	})
}

func (*ListModelsTool) Preview(json.RawMessage) string { return "List available chat models" }

type SwitchModelTool struct{}

func (*SwitchModelTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name: SwitchModelToolName,
		Description: "Switch this chat session's model on explicit user request (at most once per turn). " +
			"Send the exact target the user spoke (e.g. 'Astra' or 'auto'); do not invent provider:model, do not list first, and do not retry on ambiguous/not_found/unavailable.",
		Schema: map[string]any{
			"type": "object", "required": []any{"target"}, "additionalProperties": false,
			"properties": map[string]any{"target": map[string]any{"type": "string", "description": "Required spoken model name, 'provider:model', or 'auto'."}},
		},
	}
}

func (*SwitchModelTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	var p struct{ Target string }
	return runLiveModelTool(ctx, args, &p, false, SwitchModelToolName, func(fn LiveModelControlFunc) (string, error) {
		target := strings.TrimSpace(p.Target)
		if target == "" {
			return "", tools.NewToolError(tools.ErrInvalidParams, "a target model or 'auto' is required")
		}
		return fn(ctx, target, "", "")
	})
}

func (*SwitchModelTool) Preview(args json.RawMessage) string {
	var p struct{ Target string }
	if json.Unmarshal(args, &p) == nil && strings.TrimSpace(p.Target) != "" {
		return "Switch chat model to " + liveControlPreviewText(strings.TrimSpace(p.Target))
	}
	return "Switch the current chat model"
}

type ModelOutcomeKind string

const (
	ModelSwitched    ModelOutcomeKind = "switched"
	ModelListed      ModelOutcomeKind = "listed"
	ModelAmbiguous   ModelOutcomeKind = "ambiguous"
	ModelNotFound    ModelOutcomeKind = "not_found"
	ModelUnavailable ModelOutcomeKind = "unavailable"
	ModelFailOpen    ModelOutcomeKind = "fail_open"
	ModelError       ModelOutcomeKind = "provider_error"
)

type ModelOutcome struct {
	Kind   ModelOutcomeKind
	Answer string
}

// ResolveModel runs the restricted model-only resolver for classify mode.
func (e *Executor) ResolveModel(ctx context.Context, sessionID string, request live.RouteRequest) (ModelOutcome, error) {
	activity := &liveModelResolverActivity{}
	answer, err := e.runResolverTurn(ctx, sessionID, request, "live model resolver", liveModelResolverSystemPrompt, e.host.ModelAuthority, func(cancel context.CancelFunc) []core.Tool {
		return []core.Tool{
			&liveModelResolverTool{Tool: &ListModelsTool{}, activity: activity},
			&liveModelResolverTool{Tool: &SwitchModelTool{}, activity: activity, cancel: cancel, finishing: true},
		}
	})
	if outcome := activity.outcome(answer); err == nil || outcome.Kind != ModelFailOpen {
		return outcome, nil
	}
	return ModelOutcome{Kind: ModelError}, err
}

type modelRef = modelcatalog.LiveRef

type ModelResult struct {
	Status   string     `json:"status"`
	Current  modelRef   `json:"current"`
	Previous *modelRef  `json:"previous,omitempty"`
	Matches  []modelRef `json:"matches,omitempty"`
	HasMore  bool       `json:"has_more"`
	Reason   string     `json:"reason,omitempty"`
}

type liveModelResolverActivity struct {
	switchStarted            atomic.Bool
	mu                       sync.Mutex
	switchResult, lastList   *ModelResult
	switchFailed, listFailed bool
}

type liveModelResolverTool struct {
	core.Tool
	activity  *liveModelResolverActivity
	cancel    context.CancelFunc
	finishing bool
}

func (t *liveModelResolverTool) IsFinishingTool() bool { return t.finishing }

func (t *liveModelResolverTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	if t.Tool.Spec().Name == SwitchModelToolName && !t.activity.switchStarted.CompareAndSwap(false, true) {
		if _, err := liveModelAuthority(ctx); err != nil {
			return core.ToolOutput{}, err
		}
		return core.ToolOutput{}, errors.New("only one switch_model attempt is allowed per turn")
	}
	output, err := t.Tool.Execute(ctx, args)
	if !controlAttemptRejected(err) {
		t.activity.record(t.Tool.Spec().Name, output, err)
		if t.cancel != nil {
			t.cancel()
		}
	}
	return output, err
}

func (a *liveModelResolverActivity) record(name string, output core.ToolOutput, err error) {
	if controlAttemptRejected(err) {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var p ModelResult
	valid := err == nil && json.Unmarshal([]byte(output.Content), &p) == nil
	if name == SwitchModelToolName && a.switchResult == nil && !a.switchFailed {
		if valid {
			a.switchResult = &p
		} else {
			a.switchFailed = true
		}
	} else if name == ListModelsToolName {
		if valid {
			a.lastList = &p
		} else {
			a.listFailed = true
		}
	}
}

func (a *liveModelResolverActivity) outcome(prose string) ModelOutcome {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.switchResult != nil {
		return modelSwitchOutcome(*a.switchResult)
	}
	if a.switchFailed {
		return ModelOutcome{Kind: ModelUnavailable, Answer: "I couldn't change the model right now. No change."}
	}
	if a.lastList != nil && a.lastList.Status == "listed" {
		if text := strings.TrimSpace(prose); text != "" && !claimsModelSwitch(text) {
			return ModelOutcome{Kind: ModelListed, Answer: liveControlClipAnswer(text)}
		}
		if cur := modelLabel(a.lastList.Current); cur != "" {
			return ModelOutcome{Kind: ModelListed, Answer: liveControlClipAnswer("Current model: " + cur + ".")}
		}
		return ModelOutcome{Kind: ModelListed, Answer: "No matching models were found."}
	}
	if a.lastList != nil || a.listFailed {
		return ModelOutcome{Kind: ModelUnavailable, Answer: "I couldn't check the available models right now."}
	}
	return ModelOutcome{Kind: ModelFailOpen}
}

func (a *liveModelResolverActivity) unswitchedSwitchOutcome() (ModelOutcome, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.switchResult != nil && a.switchResult.Status != "switched" {
		return modelSwitchOutcome(*a.switchResult), true
	}
	if a.switchFailed {
		return ModelOutcome{Kind: ModelUnavailable, Answer: "I couldn't change the model right now. No change."}, true
	}
	return ModelOutcome{}, false
}

func claimsModelSwitch(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "switched") || strings.Contains(lower, "swapped") ||
		strings.Contains(lower, "changed the model") || strings.Contains(lower, "changed to")
}

func modelSwitchOutcome(res ModelResult) ModelOutcome {
	switch res.Status {
	case "switched":
		target := modelLabel(res.Current)
		if target == "" {
			return ModelOutcome{Kind: ModelSwitched, Answer: "Switched the chat model."}
		}
		if res.Previous != nil && res.Previous.Provider == res.Current.Provider && res.Previous.Model == res.Current.Model {
			return ModelOutcome{Kind: ModelSwitched, Answer: liveControlClipAnswer("This session is already using " + target + ".")}
		}
		return ModelOutcome{Kind: ModelSwitched, Answer: liveControlClipAnswer("Switched the chat model to " + target + ".")}
	case "ambiguous":
		labels := make([]string, 0, min(modelcatalog.LiveMaxMatches, len(res.Matches)))
		for _, ref := range res.Matches[:min(modelcatalog.LiveMaxMatches, len(res.Matches))] {
			if label := modelLabel(ref); label != "" {
				labels = append(labels, label)
			}
		}
		if len(labels) == 0 {
			return ModelOutcome{Kind: ModelAmbiguous, Answer: "Multiple models matched, so the model did not change. Which model did you mean?"}
		}
		if len(labels) == 1 {
			return ModelOutcome{Kind: ModelAmbiguous, Answer: liveControlClipAnswer("Did you mean " + labels[0] + "? No change yet.")}
		}
		suffix := "?"
		if res.HasMore {
			suffix = ", or another?"
		}
		return ModelOutcome{Kind: ModelAmbiguous, Answer: liveControlClipAnswer("Multiple models matched, so the model did not change. Which one did you mean: " + strings.Join(labels, ", ") + suffix)}
	case "not_found":
		if cur := modelLabel(res.Current); cur != "" {
			return ModelOutcome{Kind: ModelNotFound, Answer: liveControlClipAnswer("I couldn't find that model, so the session stayed on " + cur + ".")}
		}
		return ModelOutcome{Kind: ModelNotFound, Answer: "I couldn't find that model, so nothing changed."}
	case "unavailable":
		if reason := strings.TrimSpace(res.Reason); reason != "" {
			return ModelOutcome{Kind: ModelUnavailable, Answer: liveControlClipAnswer(reason)}
		}
		return ModelOutcome{Kind: ModelUnavailable, Answer: "I couldn't select that model right now. No change."}
	default:
		return ModelOutcome{Kind: ModelUnavailable, Answer: "I couldn't confirm a model change. No change."}
	}
}

func modelLabel(ref modelRef) string {
	label, provider := strings.TrimSpace(ref.Label), strings.TrimSpace(ref.Provider)
	if label == "" {
		label = strings.TrimSpace(ref.Model)
	}
	if label == "" {
		return provider
	}
	if provider == "" || strings.Contains(strings.ToLower(label), strings.ToLower(provider)) {
		return label
	}
	return fmt.Sprintf("%s (%s)", label, provider)
}
