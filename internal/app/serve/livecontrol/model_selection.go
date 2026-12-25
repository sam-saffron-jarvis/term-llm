package livecontrol

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/app/serve/modelcatalog"
)

var ErrModelBusy = errors.New("conversation is busy")

func (r ModelResult) encode() (string, error) {
	data, err := json.Marshal(r)
	return string(data), err
}

// ApplyModelRequest resolves a spoken selection before invoking the bound host.
// A list, ambiguous target, or unsupported effort must never reach apply.
func ApplyModelRequest(ctx context.Context, request ModelRequest, current modelRef, catalog modelcatalog.LiveCatalog, apply func(modelRef) (modelRef, error)) (string, error) {
	result := ModelResult{Status: "listed", Current: current}
	target, effort := request.Target, request.Effort
	if request.CurrentOnly && target == "" {
		return result.encode()
	}
	effortOnly := strings.EqualFold(target, "current")
	if effortOnly {
		target = current.Provider + ":" + current.Model
	}
	query, provider := request.Query, request.Provider
	var next modelRef
	if !strings.EqualFold(target, "auto") {
		if target != "" {
			query, provider = target, ""
		}
		matches, more, exact, err := catalog.Matches(ctx, query, provider, current)
		if err != nil {
			return "", errors.New("model catalog unavailable")
		}
		if target == "" || !exact || len(matches) == 0 {
			result.Matches, result.HasMore = matches, more
			if matches == nil {
				result.Matches = []modelRef{}
			}
			if target != "" {
				result.Status = "ambiguous"
				result.RequestedEffort = effort
				if len(matches) == 0 {
					result.Status = "not_found"
				}
			}
			return result.encode()
		}
		next = matches[0]
		if effortOnly && (next.Provider != current.Provider || next.Model != current.Model) {
			result.Status = "not_found"
			return result.encode()
		}
		if effort == "" && next.Provider == current.Provider && next.Model == current.Model {
			next.Effort = current.Effort
		}
	}
	if effort != "" && effort != "default" {
		if next.Provider == "" {
			result.Status = "unavailable"
			result.Reason = "Switch to auto first, then set the effort. No change."
			return result.encode()
		}
		if len(next.Efforts) == 0 {
			next.Efforts = catalog.Efforts(ctx, next)
		}
		if !slices.Contains(next.Efforts, effort) {
			result.Status = "unavailable"
			result.Reason = "That selection doesn't offer that effort. No change."
			if len(next.Efforts) > 0 {
				result.Reason += " Available efforts: " + strings.Join(next.Efforts, ", ") + "."
			}
			return result.encode()
		}
		next.Effort = effort
	}
	selected, err := apply(next)
	if err != nil {
		result.Status = "unavailable"
		result.Reason = "Could not select that model. No change."
		if errors.Is(err, ErrModelBusy) {
			result.Reason = "This conversation is busy. Try again when the turn finishes."
		}
		return result.encode()
	}
	result.Status, result.Previous, result.Current = "switched", &current, selected
	return result.encode()
}
