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

const modelEffortHint = ` Put an explicit effort in the separate effort field ("Sol high" means target "Sol", effort "high"). Use target "current" for effort-only changes. When resolving a choice, copy its effort too: after "Astra (chatgpt) at high effort, Astra (openai) at high effort", "the first one" means {"target":"chatgpt:Astra","effort":"high"}. If a provider is named, use provider:model ("ChatGPT Sol 6.2 high" means {"target":"chatgpt:Sol 6.2","effort":"high"}). `

const liveModelResolverSystemPrompt = `Resolve one spoken request about this chat session's model or reasoning effort using only list_models and switch_model.
- Use list_models to check the current model or list/search models; never call switch_model unless the user explicitly asks to change or reset the model or effort (or picks from models just listed in the recent conversation, like "the second one").
- If asked only about the current model or effort, set current_only=true.
- For an explicit switch, call switch_model once directly with the exact target the user spoke (e.g. "Astra" or "auto")—never invent a provider:model prefix, never list first, and never retry after ambiguous, not_found, or unavailable. Only use "provider:model" when the user named that provider or picked an already-listed choice.
- Never claim a switch unless switch_model returned status "switched". For non-model requests, call no tools.` + modelEffortHint

type ModelRequest struct {
	Target, Effort  string
	Query, Provider string
	CurrentOnly     bool
}

type LiveModelControlFunc func(ctx context.Context, request ModelRequest) (string, error)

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
				"current_only": map[string]any{"type": "boolean", "description": "Only report the active chat model; skip searching."},
				"query":        map[string]any{"type": "string", "description": "Optional search filter."},
				"provider":     map[string]any{"type": "string", "description": "Optional provider filter."},
			},
		},
	}
}

func (*ListModelsTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	var p struct {
		Query, Provider string
		CurrentOnly     bool `json:"current_only"`
	}
	return runLiveModelTool(ctx, args, &p, true, ListModelsToolName, func(fn LiveModelControlFunc) (string, error) {
		return fn(ctx, ModelRequest{Query: strings.TrimSpace(p.Query), Provider: strings.TrimSpace(p.Provider), CurrentOnly: p.CurrentOnly})
	})
}

func (*ListModelsTool) Preview(json.RawMessage) string { return "List available chat models" }

type SwitchModelTool struct{}

func (*SwitchModelTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name: SwitchModelToolName,
		Description: "Switch this chat session's model or effort on explicit user request (at most once per turn). " + modelEffortHint +
			"Send the exact target the user spoke (e.g. 'Astra' or 'auto'); do not invent provider:model, do not list first, and do not retry on ambiguous/not_found/unavailable.",
		Schema: map[string]any{
			"type": "object", "required": []any{"target"}, "additionalProperties": false,
			"properties": map[string]any{"target": map[string]any{"type": "string", "description": "Spoken model name, 'provider:model', 'auto' to reset the model, or 'current' to change effort only."},
				"effort": map[string]any{"type": "string", "description": "Requested reasoning effort, e.g. low, medium, high, xhigh, max, or default to clear. Omit unless requested."}},
		},
	}
}

func (*SwitchModelTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	var p struct{ Target, Effort string }
	return runLiveModelTool(ctx, args, &p, false, SwitchModelToolName, func(fn LiveModelControlFunc) (string, error) {
		target := strings.TrimSpace(p.Target)
		if target == "" {
			return "", tools.NewToolError(tools.ErrInvalidParams, "a target model or 'auto' is required")
		}
		effort := strings.ToLower(strings.TrimSpace(p.Effort))
		if strings.EqualFold(target, "current") && effort == "" {
			return "", tools.NewToolError(tools.ErrInvalidParams, "current requires an effort")
		}
		return fn(ctx, ModelRequest{Target: target, Effort: effort})
	})
}

func (*SwitchModelTool) Preview(args json.RawMessage) string {
	var p struct{ Target, Effort string }
	if json.Unmarshal(args, &p) == nil && strings.TrimSpace(p.Target) != "" {
		if p.Effort != "" {
			p.Target += " at " + p.Effort + " effort"
		}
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
	_, err := e.runResolverTurn(ctx, sessionID, request, "live model resolver", liveModelResolverSystemPrompt, e.host.ModelAuthority, func(cancel context.CancelFunc) []core.Tool {
		return []core.Tool{
			&liveModelResolverTool{Tool: &ListModelsTool{}, activity: activity},
			&liveModelResolverTool{Tool: &SwitchModelTool{}, activity: activity, cancel: cancel, finishing: true},
		}
	})
	if outcome := activity.outcome(); err == nil || outcome.Kind != ModelFailOpen {
		return outcome, nil
	}
	return ModelOutcome{Kind: ModelError}, err
}

type modelRef = modelcatalog.LiveRef

type ModelResult struct {
	Status          string     `json:"status"`
	Current         modelRef   `json:"current"`
	Previous        *modelRef  `json:"previous,omitempty"`
	Matches         []modelRef `json:"matches"`
	HasMore         bool       `json:"has_more"`
	Reason          string     `json:"reason,omitempty"`
	RequestedEffort string     `json:"requested_effort,omitempty"`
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
	if controlAttemptRejected(err) {
		if t.Tool.Spec().Name == SwitchModelToolName {
			t.activity.switchStarted.Store(false)
		}
	} else {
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

func (a *liveModelResolverActivity) outcome() ModelOutcome {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.switchResult != nil {
		return modelSwitchOutcome(*a.switchResult)
	}
	if a.switchFailed {
		return ModelOutcome{Kind: ModelUnavailable, Answer: "I couldn't change the model right now. No change."}
	}
	if a.lastList != nil && a.lastList.Status == "listed" {
		r := a.lastList
		text := "Current model: " + modelLabel(r.Current)
		if r.Current.Effort == "" {
			text += " at default effort"
		}
		text += "."
		if r.Matches != nil {
			labels := modelLabels(r.Matches)
			if len(labels) == 0 {
				text += " No matches."
			} else {
				text += " Choices: " + strings.Join(labels, ", ") + "."
			}
			if r.HasMore {
				text += " More available; narrow by model or provider."
			}
		}
		return ModelOutcome{Kind: ModelListed, Answer: liveControlClipAnswer(text)}
	}
	if a.lastList != nil || a.listFailed {
		return ModelOutcome{Kind: ModelUnavailable, Answer: "I couldn't check the available models right now."}
	}
	return ModelOutcome{Kind: ModelFailOpen}
}

func modelLabels(matches []modelRef) []string {
	var labels []string
	for _, ref := range matches[:min(modelcatalog.LiveMaxMatches, len(matches))] {
		if label := modelLabel(ref); label != "" {
			labels = append(labels, label)
		}
	}
	return labels
}

func modelSwitchOutcome(res ModelResult) ModelOutcome {
	switch res.Status {
	case "switched":
		target := modelLabel(res.Current)
		if res.Previous != nil && res.Previous.Effort != "" && res.Current.Effort == "" {
			target += " at default effort"
		}
		if target == "" {
			return ModelOutcome{Kind: ModelSwitched, Answer: "Switched the chat model."}
		}
		if res.Previous != nil && res.Previous.Provider == res.Current.Provider && res.Previous.Model == res.Current.Model {
			if res.Previous.Effort != res.Current.Effort {
				return ModelOutcome{Kind: ModelSwitched, Answer: liveControlClipAnswer("Now using " + target + ".")}
			}
			return ModelOutcome{Kind: ModelSwitched, Answer: liveControlClipAnswer("This session is already using " + target + ".")}
		}
		return ModelOutcome{Kind: ModelSwitched, Answer: liveControlClipAnswer("Switched the chat model to " + target + ".")}
	case "ambiguous":
		for i := range res.Matches {
			res.Matches[i].Effort = res.RequestedEffort
		}
		labels := modelLabels(res.Matches)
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
	if provider != "" && !strings.Contains(strings.ToLower(label), strings.ToLower(provider)) {
		label = fmt.Sprintf("%s (%s)", label, provider)
	}
	if ref.Effort != "" {
		label += " at " + ref.Effort + " effort"
	}
	return label
}
