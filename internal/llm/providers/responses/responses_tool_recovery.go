package responses

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

func (h *responsesStreamEventHandler) tryRecoverIncompleteToolCall(reason string) bool {
	if h.ordered != nil || !core.IsTruncationTerminationReason(reason) || !h.toolState.canRecoverIncomplete() {
		return false
	}
	runtimeoutput.Warn("Responses API response incomplete during tool call; returning corrective tool error",
		"reason", reason, "tool_calls", len(h.toolState.order))
	h.recoveredIncomplete = true
	h.incompleteReason = reason
	// Drop partial replay items so the follow-up turn rebuilds the assistant
	// turn from structured parts (including sanitized unfinished calls).
	h.replayItems = nil
	h.outputItems = nil
	if h.client != nil {
		h.client.clearLastResponseIDIfGeneration(h.responseStateGeneration, h.stateSessionID, "")
	}
	return true
}

func sanitizeResponsesFunctionCallReplay(item responsesOutputItem, streamedArgs string, raw json.RawMessage) json.RawMessage {
	if item.Type != "function_call" {
		return raw
	}
	effectiveArgs := item.Arguments
	if effectiveArgs == "" {
		effectiveArgs = streamedArgs
	}
	trimmed := strings.TrimSpace(effectiveArgs)
	if trimmed != "" && json.Valid([]byte(trimmed)) && !strings.EqualFold(strings.TrimSpace(item.Status), "incomplete") {
		return raw
	}
	return rewriteResponsesFunctionCallArguments(raw)
}

func sanitizeResponsesReplayRaw(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || !bytes.Contains(raw, []byte(`"function_call"`)) {
		return append(json.RawMessage(nil), raw...)
	}
	var item struct {
		Type      string `json:"type"`
		Arguments string `json:"arguments"`
		Status    string `json:"status"`
	}
	if err := json.Unmarshal(raw, &item); err != nil || item.Type != "function_call" {
		return append(json.RawMessage(nil), raw...)
	}
	trimmed := strings.TrimSpace(item.Arguments)
	if trimmed != "" && json.Valid([]byte(trimmed)) && !strings.EqualFold(strings.TrimSpace(item.Status), "incomplete") {
		return append(json.RawMessage(nil), raw...)
	}
	return rewriteResponsesFunctionCallArguments(raw)
}

func sanitizeResponsesToolArgs(raw json.RawMessage) string {
	args := strings.TrimSpace(string(raw))
	if args == "" || !json.Valid([]byte(args)) {
		return "{}"
	}
	return args
}

func rewriteResponsesFunctionCallArguments(raw json.RawMessage) json.RawMessage {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return append(json.RawMessage(nil), raw...)
	}
	obj["arguments"] = json.RawMessage(`"{}"`)
	if sanitized, err := json.Marshal(obj); err == nil {
		return sanitized
	}
	return append(json.RawMessage(nil), raw...)
}
