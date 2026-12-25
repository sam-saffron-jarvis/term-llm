package agentwait

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/formatutil"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentrun"
	"github.com/term-llm/term-llm/internal/tools/agentwake"
)

const (
	WaitToolName     = "wait_agent"
	ContinueToolName = "continue_agent"
	CancelToolName   = "cancel_agent"
	ListToolName     = "list_agents"

	DefaultWaitSeconds = 240
)

const childRefDescription = "Exact child session ID or handle from a receipt or list_agents, in this parent session. Never infer it from a label."

// Spec returns the schema for one agent lifecycle control tool.
func Spec(name string) core.ToolSpec {
	props := map[string]any{}
	required := []string{}
	description := ""
	switch name {
	case WaitToolName:
		props["agent_ids"] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Exact child session IDs or handles from a receipt or list_agents, in this parent session; each must name a distinct child. Never infer one from a label."}
		props["mode"] = map[string]any{"type": "string", "enum": []string{"collect", "peek", "watch"}, "description": "collect (default) returns results and media; peek returns status only; watch registers the current generations for a host lifecycle wake without collecting"}
		props["return_when"] = map[string]any{"type": "string", "enum": []string{"all", "any"}, "description": "all (default) waits for all targets; any waits for an eligible result, skipping already-collected targets. In collect mode, any collects one result and previews the other targets. Not used by peek."}
		props["max_wait"] = map[string]any{"type": "integer", "minimum": 0, "maximum": 3600, "description": fmt.Sprintf("Collect budget in seconds: omitted or null uses %d, explicit 0 collects ready results immediately. Omit or use null/0 for peek/watch.", DefaultWaitSeconds)}
		props["fail_fast"] = map[string]any{"type": "boolean", "description": "For collect or watch with return_when all, return or wake early on an eligible non-success terminal result"}
		props["note"] = map[string]any{"type": "string", "description": "Watch-only note (up to 1000 characters) included in the lifecycle notice"}
		required = []string{"agent_ids"}
		description = "Collect child results, peek at status, or register a durable watch. Collect blocks by default; peek never collects. For an earlier or subset wake on supported hosts, watch and yield if pending or ready, then collect the listed results. Do not sleep, repeatedly poll, or duplicate child work. No mode cancels children."
	case ContinueToolName:
		props["agent_id"] = map[string]any{"type": "string", "description": childRefDescription}
		props["instructions"] = map[string]any{"type": "string", "description": "New instruction for a stopped agent, or steering for a running agent"}
		props["force"] = map[string]any{"type": "boolean", "description": "Force resumption despite possible concurrent work on another host; may duplicate side effects"}
		props["wait"] = map[string]any{"type": "integer", "minimum": 0, "maximum": 3600}
		props["label"] = map[string]any{"type": "string", "maxLength": formatutil.MaxDisplayLabelRunes, "description": "Update the user-visible assignment when resuming or steering. Omit or pass null to keep it; an empty string clears it. Does not change identity."}
		required = []string{"agent_id"}
		description = "Steer a running agent or resume a stopped agent with a fresh turn budget."
	case CancelToolName:
		props["agent_id"] = map[string]any{"type": "string", "description": childRefDescription}
		required = []string{"agent_id"}
		description = "Cancel an agent and its active descendants; it may be resumed later."
	case ListToolName:
		props["status"] = map[string]any{
			"type":        "string",
			"description": "Optional status filter; omit or use \"all\" to list every agent.",
			"enum":        []string{"all", "queued", "running", "awaiting_approval", "completed", "turn_limit", "cancelled", "interrupted", "failed", "running_elsewhere"},
		}
		description = "List agents belonging to this parent session, including interrupted agents from earlier processes."
	}
	return core.ToolSpec{Name: name, Description: description, Schema: map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}}
}

// State is one wait target snapshot. Handle is an opaque host entry.
type State struct {
	ID     string
	Record session.AgentRun
	Handle any
	Done   <-chan struct{}
	Err    error
}

// settled reports whether a target's result is ready to collect. A local run
// turns terminal before its final save, and it can be continued only once Done
// closes. Stored rows have no Done.
func (s State) settled() bool {
	if !agentrun.Terminal(s.Record.Status) {
		return false
	}
	if s.Done == nil {
		return true
	}
	select {
	case <-s.Done:
		return true
	default:
		return false
	}
}

// Host supplies tools-package child state to wait operations.
type Host interface {
	Snapshot(ctx context.Context, parent string, ids []string) []State
	Attach(handle any) any
	Detach(handle any, token any)
	Wait(ctx context.Context, handle any, budget time.Duration) bool
	Deliver(ctx context.Context, record session.AgentRun, handle any) core.ToolOutput
	Status(ctx context.Context, record session.AgentRun) string
	Watch(ctx context.Context, parent string, a WaitArgs) (agentwake.Registration, error)
}

// ControlArgs are the arguments shared by the agent lifecycle control tools.
type ControlArgs struct {
	AgentID      string  `json:"agent_id"`
	Instructions string  `json:"instructions"`
	Force        bool    `json:"force"`
	Wait         *int    `json:"wait"`
	Status       string  `json:"status"`
	Label        *string `json:"label"` // nil keeps the label; "" clears it
}

// WaitArgs are the arguments to wait_agent.
type WaitArgs struct {
	AgentIDs   []string `json:"agent_ids"`
	Mode       string   `json:"mode"`
	ReturnWhen string   `json:"return_when"`
	MaxWait    *int     `json:"max_wait"`
	FailFast   bool     `json:"fail_fast"`
	Note       string   `json:"note"`
}

// DecodeArgs rejects unknown fields rather than silently treating an invalid
// status-only request as collection.
func DecodeArgs(raw json.RawMessage) (WaitArgs, error) {
	var a WaitArgs
	if !json.Valid(raw) {
		return a, fmt.Errorf("invalid JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	err := dec.Decode(&a)
	return a, err
}

func (a *WaitArgs) validate() error {
	if len(a.AgentIDs) == 0 {
		return fmt.Errorf("agent_ids is required")
	}
	if a.Mode == "" {
		a.Mode = "collect"
	}
	if a.Mode != "collect" && a.Mode != "peek" && a.Mode != "watch" {
		return fmt.Errorf("mode must be collect, peek, or watch")
	}
	if a.ReturnWhen == "" {
		a.ReturnWhen = "all"
	}
	if a.ReturnWhen != "all" && a.ReturnWhen != "any" {
		return fmt.Errorf("return_when must be all or any")
	}
	maxWait := a.waitSeconds()
	if maxWait < 0 || maxWait > 3600 {
		return fmt.Errorf("max_wait must be between 0 and 3600")
	}
	if a.Mode != "collect" && maxWait != 0 {
		return fmt.Errorf("positive max_wait requires mode collect")
	}
	if a.Mode == "peek" && a.ReturnWhen != "all" {
		return fmt.Errorf("return_when any is not supported in mode peek")
	}
	if a.FailFast && (a.Mode == "peek" || a.ReturnWhen != "all") {
		return fmt.Errorf("fail_fast requires mode collect or watch with return_when all")
	}
	if a.Note != "" && a.Mode != "watch" {
		return fmt.Errorf("note requires mode watch")
	}
	return nil
}

func (a WaitArgs) waitSeconds() int {
	if a.MaxWait != nil {
		return *a.MaxWait
	}
	if a.Mode == "collect" {
		return DefaultWaitSeconds
	}
	return 0
}

// Wait implements wait_agent. A non-nil error is a tool-facing failure.
func Wait(ctx context.Context, parent string, a WaitArgs, h Host) (core.ToolOutput, error) {
	if err := a.validate(); err != nil {
		return core.ToolOutput{}, err
	}
	if a.Mode == "watch" {
		return registerWatch(ctx, parent, a, h)
	}
	list := h.Snapshot(ctx, parent, a.AgentIDs)
	for _, state := range list {
		if state.Err != nil {
			return core.ToolOutput{}, fmt.Errorf("%s: %w", state.ID, state.Err)
		}
	}
	if a.Mode == "peek" {
		return render(ctx, list, h, func(int, State) bool { return false }, false), nil
	}
	if a.ReturnWhen == "any" || a.FailFast {
		return waitEarly(ctx, parent, a, list, h)
	}
	return waitAll(ctx, parent, a, list, h), nil
}

func statusRow(ctx context.Context, record session.AgentRun, h Host) map[string]any {
	var row map[string]any
	decoder := json.NewDecoder(strings.NewReader(h.Status(ctx, record)))
	decoder.UseNumber()
	if decoder.Decode(&row) != nil || row == nil {
		row = map[string]any{"agent_id": record.ID, "status": record.Status, "run_generation": record.RunGeneration}
	}
	delete(row, "output")
	delete(row, "error")
	delete(row, "type")
	delete(row, "next")
	row["status_only"] = true
	return row
}

func registerWatch(ctx context.Context, parent string, a WaitArgs, h Host) (core.ToolOutput, error) {
	watch, err := h.Watch(ctx, parent, a)
	if err != nil {
		return core.ToolOutput{}, err
	}
	rows := make([]map[string]any, 0, len(watch.Targets))
	for i, target := range watch.Targets {
		row := statusRow(ctx, target, h)
		row["watch_id"], row["watch_status"] = watch.ID, watch.Status
		if i == 0 {
			row["return_when"], row["fail_fast"], row["next"] = a.ReturnWhen, a.FailFast, watch.Next
			if a.Note != "" {
				row["note"] = a.Note
			}
		}
		rows = append(rows, row)
	}
	data, _ := json.Marshal(rows)
	return core.TextOutput(string(data)), nil
}

func waitAll(ctx context.Context, parent string, a WaitArgs, list []State, h Host) core.ToolOutput {
	maxWait := a.waitSeconds()
	deadline := time.Now().Add(time.Duration(maxWait) * time.Second)
	var results waitResults
	for _, state := range list {
		if maxWait > 0 {
			state = h.Snapshot(ctx, parent, []string{state.ID})[0]
		}
		if state.Err == nil && state.Handle != nil && !state.settled() {
			if remaining := time.Until(deadline); remaining > 0 {
				attached := h.Attach(state.Handle)
				h.Wait(ctx, state.Handle, remaining)
				if attached != nil {
					h.Detach(state.Handle, attached)
				}
				state = h.Snapshot(ctx, parent, []string{state.ID})[0]
			}
		}
		results.add(ctx, state, h, true, maxWait > 0)
	}
	return results.output()
}

// waitEarly watches all local completion channels so a slow first target
// cannot hide a ready result (any) or a failure (fail_fast).
func waitEarly(ctx context.Context, parent string, a WaitArgs, list []State, h Host) (core.ToolOutput, error) {
	budget := time.Duration(a.waitSeconds()) * time.Second
	if budget == 0 {
		return renderEarly(ctx, a, list, h, false), nil
	}
	list, err := awaitEarly(ctx, parent, a, list, h, budget)
	if err != nil {
		return core.ToolOutput{}, err
	}
	return renderEarly(ctx, a, list, h, true), nil
}

func awaitEarly(ctx context.Context, parent string, a WaitArgs, list []State, h Host, budget time.Duration) ([]State, error) {
	waitCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	attachments := make(map[any]any)
	defer func() {
		for handle, token := range attachments {
			if token != nil {
				h.Detach(handle, token)
			}
		}
	}()
	for waitCtx.Err() == nil && earlyResult(a, list) < 0 {
		cases := []reflect.SelectCase{{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(waitCtx.Done())}}
		seen := make(map[<-chan struct{}]bool)
		for _, state := range list {
			if state.Err != nil || state.settled() || state.Done == nil || seen[state.Done] {
				continue
			}
			seen[state.Done] = true
			if _, attached := attachments[state.Handle]; !attached {
				attachments[state.Handle] = h.Attach(state.Handle)
			}
			cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(state.Done)})
		}
		// A terminal child can finish its final save while we attach to a
		// sibling. If settled() then skipped its Done above, recheck before
		// blocking on just the remaining children and the wait budget.
		if len(cases) == 1 || earlyResult(a, list) >= 0 {
			break
		}
		if _, err := core.WithCodeModeWait(ctx, func() (int, error) {
			chosen, _, _ := reflect.Select(cases)
			return chosen, nil
		}); err != nil {
			return nil, err
		}
		list = h.Snapshot(ctx, parent, a.AgentIDs)
	}
	return list, nil
}

func earlyResult(a WaitArgs, list []State) int {
	chosen := -1
	for i, state := range list {
		r := state.Record
		if state.Err != nil || !state.settled() || !r.CollectedAt.IsZero() || (a.FailFast && r.Status == "completed") {
			continue
		}
		if chosen < 0 || r.UpdatedAt.Before(list[chosen].Record.UpdatedAt) {
			chosen = i
		}
	}
	return chosen
}

func renderEarly(ctx context.Context, a WaitArgs, list []State, h Host, waited bool) core.ToolOutput {
	chosen := earlyResult(a, list)
	return render(ctx, list, h, func(i int, state State) bool {
		if a.ReturnWhen == "any" {
			return i == chosen
		}
		return chosen < 0 || (state.settled() && state.Record.CollectedAt.IsZero())
	}, waited && chosen < 0)
}

func render(ctx context.Context, list []State, h Host, collect func(int, State) bool, observe bool) core.ToolOutput {
	var results waitResults
	for i, state := range list {
		results.add(ctx, state, h, collect(i, state), observe)
	}
	return results.output()
}

type waitResults struct {
	rows  []json.RawMessage
	media []core.MediaArtifact
}

func (r *waitResults) add(ctx context.Context, state State, h Host, collect, observe bool) {
	var data json.RawMessage
	switch {
	case state.Err != nil:
		data, _ = json.Marshal(map[string]string{"agent_id": state.ID, "error": state.Err.Error()})
	case collect:
		Observe(ctx, state.Record, observe)
		out := h.Deliver(ctx, state.Record, state.Handle)
		data = json.RawMessage(out.Content)
		r.media = append(r.media, out.Media...)
	default:
		// An unsatisfied blocking any still owns its unresolved waits.
		Observe(ctx, state.Record, observe)
		data, _ = json.Marshal(statusRow(ctx, state.Record, h))
	}
	r.rows = append(r.rows, data)
}

func (r *waitResults) output() core.ToolOutput {
	data, _ := json.Marshal(r.rows)
	out := core.TextOutput(string(data))
	out.Media = core.NormalizeMedia(r.media, nil)
	return out
}
