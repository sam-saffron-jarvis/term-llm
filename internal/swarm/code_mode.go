package swarm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// CodeOptions contains execution options for a swarm launched by Code Mode.
type CodeOptions struct {
	Label                 string
	Concurrency, MaxTurns int
}

// ParseCodeMode validates a Code Mode request without reading a manifest file.
func ParseCodeMode(ctx context.Context, raw json.RawMessage) (Plan, CodeOptions, error) {
	if err := ctx.Err(); err != nil {
		return Plan{}, CodeOptions{}, err
	}
	var opts CodeOptions
	var model string
	var source *string
	var agents []json.RawMessage
	var override []string
	if err := decodeCodeObject(raw, map[string]any{
		"label": &opts.Label, "concurrency": &opts.Concurrency, "max_turns": &opts.MaxTurns,
		"model": &model, "source": &source, "agents": &agents, "tools": &override,
	}); err != nil {
		return Plan{}, CodeOptions{}, fmt.Errorf("swarm.run options: %w", err)
	}
	if opts.Concurrency < 0 || opts.Concurrency > maxSwarmMembers {
		return Plan{}, CodeOptions{}, fmt.Errorf("swarm concurrency must be between 0 and %d", maxSwarmMembers)
	}
	if opts.MaxTurns < 0 {
		return Plan{}, CodeOptions{}, fmt.Errorf("swarm max_turns must not be negative")
	}
	if source != nil && (agents != nil || override != nil) {
		return Plan{}, CodeOptions{}, fmt.Errorf("swarm source cannot be combined with agents or tools")
	}
	var spec manifest
	var plan Plan
	var err error
	if source != nil {
		plan.Source = *source
		spec, err = evalManifest(ctx, plan.Source, "inline swarm manifest")
	} else {
		spec.Agents, err = decodeCodeAssignments(agents)
	}
	if err != nil {
		return Plan{}, CodeOptions{}, err
	}
	plan.Members, err = expandSwarmMembers(spec.Agents, strings.TrimSpace(model))
	if err != nil {
		return Plan{}, CodeOptions{}, err
	}
	plan.Tools, err = selectSwarmTools(spec.Tools, override)
	if err != nil {
		return Plan{}, CodeOptions{}, err
	}
	return plan, opts, nil
}

func decodeCodeAssignments(rawAgents []json.RawMessage) ([]Assignment, error) {
	if rawAgents == nil {
		return nil, fmt.Errorf("swarm.run requires either source or an agents array")
	}
	if len(rawAgents) > maxSwarmMembers {
		return nil, fmt.Errorf("swarm cannot exceed %d members", maxSwarmMembers)
	}
	assignments := make([]Assignment, len(rawAgents))
	for i, raw := range rawAgents {
		a := &assignments[i]
		a.Count = 1
		if err := decodeCodeObject(raw, map[string]any{
			"agent": &a.Agent, "model": &a.Model, "prompt": &a.Prompt, "count": &a.Count,
		}); err != nil {
			return nil, fmt.Errorf("swarm agents[%d]: %w", i, err)
		}
		if a.Count < 1 {
			return nil, fmt.Errorf("swarm agents[%d].count must be a positive integer", i)
		}
	}
	return assignments, nil
}

// decodeCodeObject consumes an exact set of optional fields. Unlike decoding a
// struct, it rejects case-folded names, duplicate fields, and explicit nulls.
func decodeCodeObject(raw json.RawMessage, fields map[string]any) error {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return fmt.Errorf("invalid JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return fmt.Errorf("must be a JSON object")
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		name := token.(string) // JSON was validated and the decoder is at an object key.
		target, ok := fields[name]
		if !ok {
			return fmt.Errorf("unknown field %q", name)
		}
		if target == nil {
			return fmt.Errorf("duplicate field %q", name)
		}
		fields[name] = nil
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return err
		}
		if bytes.Equal(value, []byte("null")) {
			return fmt.Errorf("field %q must not be null", name)
		}
		if err := json.Unmarshal(value, target); err != nil {
			return fmt.Errorf("field %q: %w", name, err)
		}
	}
	return nil
}
