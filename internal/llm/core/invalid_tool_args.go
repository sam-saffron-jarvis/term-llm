package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// InvalidToolArgumentsPreview is the display preview used for a tool call
	// whose arguments were invalid or truncated JSON.
	InvalidToolArgumentsPreview = "(invalid JSON arguments)"

	// MaxConsecutiveInvalidToolArgTurns caps consecutive turns that contain only
	// invalid tool-call JSON arguments before the engine aborts the loop.
	MaxConsecutiveInvalidToolArgTurns = 3

	invalidToolArgsTailRunes = 200
)

// InvalidToolArgsLoopError reports that the model produced consecutive turns
// consisting solely of invalid tool-call JSON arguments and the engine stopped
// the loop to avoid spinning indefinitely.
type InvalidToolArgsLoopError struct {
	ConsecutiveTurns int
	LastToolName     string
	LastParseError   string
}

func (e *InvalidToolArgsLoopError) Error() string {
	if e == nil {
		return "stopped after consecutive turns of invalid tool-call JSON arguments"
	}
	base := fmt.Sprintf("stopped after %d consecutive turns of invalid tool-call JSON arguments", e.ConsecutiveTurns)
	name := strings.TrimSpace(e.LastToolName)
	parseErr := strings.TrimSpace(e.LastParseError)
	switch {
	case name != "" && parseErr != "":
		return fmt.Sprintf("%s (last tool %q: %s)", base, name, parseErr)
	case name != "":
		return fmt.Sprintf("%s (last tool %q)", base, name)
	case parseErr != "":
		return fmt.Sprintf("%s (%s)", base, parseErr)
	default:
		return base
	}
}

// IsInvalidToolArgsLoopError reports whether err indicates the engine stopped
// due to repeated invalid tool-call arguments.
func IsInvalidToolArgsLoopError(err error) bool {
	if err == nil {
		return false
	}
	var loopErr *InvalidToolArgsLoopError
	return errors.As(err, &loopErr)
}

// NewInvalidToolArgsLoopError builds an InvalidToolArgsLoopError from the last
// invalid tool call in a consecutive invalid-arguments run.
func NewInvalidToolArgsLoopError(consecutive int, last ToolCall) *InvalidToolArgsLoopError {
	var parseErr string
	if last.InvalidArguments != nil {
		parseErr = last.InvalidArguments.ParseError
	}
	return &InvalidToolArgsLoopError{
		ConsecutiveTurns: consecutive,
		LastToolName:     last.Name,
		LastParseError:   parseErr,
	}
}

// InvalidToolArgsErrorMessage builds the RoleTool error message for a tool call
// with invalid or truncated JSON arguments, preserving thought signature and
// caller provenance.
func InvalidToolArgsErrorMessage(call ToolCall, terminationReason string) Message {
	text := FormatInvalidToolArgumentsError(call.Name, call.InvalidArguments, terminationReason)
	msg := ToolErrorMessage(call.ID, call.Name, text, call.ThoughtSig)
	if call.Caller != "" && len(msg.Parts) > 0 && msg.Parts[0].ToolResult != nil {
		msg.Parts[0].ToolResult.Caller = call.Caller
	}
	return msg
}

// InvalidToolArguments records provider-detected invalid or truncated JSON tool
// arguments so the engine can return a corrective error tool result instead of
// executing the call or aborting the turn. It is transient run metadata;
// ToolCall.Arguments always holds valid sanitized JSON for safe persistence and
// provider replay.
type InvalidToolArguments struct {
	ParseError       string
	ParseOffset      int64
	RawBytes         int
	RawRunes         int
	TailSnippet      string
	Truncated        bool
	IncompleteReason string
}

// CloneInvalidToolArguments returns a shallow copy of info, or nil.
func CloneInvalidToolArguments(info *InvalidToolArguments) *InvalidToolArguments {
	if info == nil {
		return nil
	}
	copied := *info
	return &copied
}

// SanitizeToolArguments validates raw tool-call JSON arguments. When valid and
// not truncated, it returns raw as valid json.RawMessage (normalizing empty
// input to "{}" when allowEmpty is true) with a nil diagnostic. Otherwise it
// returns "{}" and a structured diagnostic suitable for building a corrective
// tool-result error without retaining oversized broken payloads.
func SanitizeToolArguments(raw string, allowEmpty bool, truncated bool, incompleteReason string) (json.RawMessage, *InvalidToolArguments) {
	reason := strings.TrimSpace(incompleteReason)
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		if allowEmpty && !truncated {
			return json.RawMessage("{}"), nil
		}
		return json.RawMessage("{}"), &InvalidToolArguments{
			ParseError:       "empty arguments (expected a JSON object)",
			RawBytes:         len(raw),
			RawRunes:         utf8.RuneCountInString(raw),
			Truncated:        truncated,
			IncompleteReason: reason,
		}
	}

	var sink json.RawMessage
	err := json.Unmarshal([]byte(trimmed), &sink)
	if err == nil && !truncated {
		return json.RawMessage(raw), nil
	}

	var parseErr string
	var parseOffset int64
	if err != nil {
		var syntaxErr *json.SyntaxError
		if errors.As(err, &syntaxErr) {
			parseErr = syntaxErr.Error()
			parseOffset = syntaxErr.Offset
		} else {
			parseErr = err.Error()
		}
	}

	return json.RawMessage("{}"), &InvalidToolArguments{
		ParseError:       parseErr,
		ParseOffset:      parseOffset,
		RawBytes:         len(raw),
		RawRunes:         utf8.RuneCountInString(raw),
		TailSnippet:      safeInvalidToolArgsSnippet(trimmed, parseOffset, invalidToolArgsTailRunes),
		Truncated:        truncated,
		IncompleteReason: reason,
	}
}

// NormalizeToolCallArguments ensures call.Arguments always contains valid JSON
// before snapshots, UI forwarding, persistence, or execution. If call.Arguments
// contains invalid JSON and InvalidArguments was not already populated by the
// provider, it sanitizes Arguments to "{}" and populates InvalidArguments.
func NormalizeToolCallArguments(call *ToolCall) {
	if call == nil {
		return
	}
	if call.InvalidArguments != nil {
		if trimmed := bytes.TrimSpace(call.Arguments); len(trimmed) == 0 || !json.Valid(trimmed) {
			call.Arguments = json.RawMessage("{}")
		}
		return
	}
	if trimmed := bytes.TrimSpace(call.Arguments); len(trimmed) > 0 && !json.Valid(trimmed) {
		sanitized, invalid := SanitizeToolArguments(string(call.Arguments), true, false, "")
		call.Arguments = sanitized
		call.InvalidArguments = invalid
	}
}

var truncationReasonReplacer = strings.NewReplacer("-", "_", " ", "_")

// IsTruncationTerminationReason reports whether a provider termination or
// incomplete reason indicates output-limit truncation.
func IsTruncationTerminationReason(reason string) bool {
	normalized := strings.ToLower(strings.TrimSpace(reason))
	normalized = truncationReasonReplacer.Replace(normalized)
	normalized = strings.TrimPrefix(strings.TrimPrefix(normalized, "response."), "finish_reason_")
	switch normalized {
	case "length", "model_length", "max_tokens", "max_output_tokens",
		"max_completion_tokens", "max_length", "model_context_window_exceeded",
		"truncated", "incomplete":
		return true
	default:
		return false
	}
}

// FormatInvalidToolArgumentsError formats a concise, concrete, actionable error
// tool result explaining why a malformed or truncated tool call was rejected.
func FormatInvalidToolArgumentsError(toolName string, info *InvalidToolArguments, terminationReason string) string {
	name := strings.TrimSpace(toolName)
	if name == "" {
		name = "(unnamed)"
	}
	if info == nil {
		info = &InvalidToolArguments{ParseError: "invalid JSON"}
	}

	truncated := info.Truncated
	reason := strings.TrimSpace(info.IncompleteReason)
	if !truncated && IsTruncationTerminationReason(terminationReason) {
		truncated = true
		if reason == "" {
			reason = strings.TrimSpace(terminationReason)
		}
	}

	var b strings.Builder
	if info.ParseError == "" && truncated {
		fmt.Fprintf(&b, "Error: truncated arguments for tool %q — the call was NOT executed.\n", name)
	} else {
		fmt.Fprintf(&b, "Error: invalid JSON arguments for tool %q — the call was NOT executed.\n", name)
	}
	if info.ParseError != "" {
		if info.ParseOffset > 0 {
			fmt.Fprintf(&b, "Parse error: %s (byte offset %d).\n", info.ParseError, info.ParseOffset)
		} else {
			fmt.Fprintf(&b, "Parse error: %s.\n", info.ParseError)
		}
	}
	fmt.Fprintf(&b, "Payload size: %d bytes (%d chars).\n", info.RawBytes, info.RawRunes)
	if truncated {
		if reason != "" {
			fmt.Fprintf(&b, "Provider status: response was truncated/incomplete (reason: %s).\n", reason)
		} else {
			b.WriteString("Provider status: response was truncated/incomplete.\n")
		}
	}
	if info.TailSnippet != "" {
		fmt.Fprintf(&b, "Tail near failure: %s\n", info.TailSnippet)
	}
	b.WriteString("How to recover: retry with valid JSON arguments. Do not re-send the same oversized payload; for large content, split it into smaller pieces (for example, write a smaller initial file and then edit/append in chunks).")
	return b.String()
}

// safeInvalidToolArgsSnippet extracts a bounded, UTF-8-safe, quoted snippet
// near the parse failure (or the end of the payload on EOF truncation) without
// scanning or copying an entire oversized payload.
func safeInvalidToolArgsSnippet(raw string, offset int64, maxRunes int) string {
	if raw == "" || maxRunes <= 0 {
		return ""
	}

	end := len(raw)
	if offset > 0 && int(offset) < len(raw) && len(raw)-int(offset) > 64 {
		end = min(len(raw), int(offset)+32)
		// Advance to the next UTF-8 rune start so we do not cut mid-rune.
		for end < len(raw) && !utf8.RuneStart(raw[end]) {
			end++
		}
	}

	// Only inspect at most maxRunes*4 bytes before end (O(1) for huge payloads).
	windowStart := 0
	if maxWindowBytes := maxRunes * utf8.UTFMax; end > maxWindowBytes {
		windowStart = end - maxWindowBytes
		for windowStart < end && !utf8.RuneStart(raw[windowStart]) {
			windowStart++
		}
	}

	window := strings.ToValidUTF8(raw[windowStart:end], "\uFFFD")
	pos := len(window)
	count := 0
	for pos > 0 && count < maxRunes {
		_, size := utf8.DecodeLastRuneInString(window[:pos])
		if size <= 0 {
			break
		}
		pos -= size
		count++
	}

	snippet := window[pos:]
	hasPrefix := windowStart > 0 || pos > 0
	hasSuffix := end < len(raw)
	if hasPrefix {
		snippet = "..." + snippet
	}
	if hasSuffix {
		snippet += "..."
	}
	return strconv.Quote(snippet)
}

// ExtractToolInfo extracts a preview string from tool call arguments.
// Used for displaying tool calls in the UI (e.g., "(path:main.go)" for read_file).
func ExtractToolInfo(call ToolCall) string {
	if call.InvalidArguments != nil {
		return InvalidToolArgumentsPreview
	}
	if len(call.Arguments) == 0 {
		return ""
	}
	var args map[string]any
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return ""
	}
	return formatToolArgs(args, 500, 5)
}

func formatToolArgs(args map[string]any, maxLen, maxParams int) string {
	if len(args) == 0 {
		return ""
	}

	type argPair struct {
		key string
		val string
	}
	var pairs []argPair

	for k, v := range args {
		var valStr string
		switch val := v.(type) {
		case string:
			if val == "" {
				continue
			}
			valStr = val
		case float64:
			if val == float64(int(val)) {
				valStr = fmt.Sprintf("%d", int(val))
			} else {
				valStr = fmt.Sprintf("%g", val)
			}
		case bool:
			valStr = fmt.Sprintf("%v", val)
		default:
			continue
		}

		if len(valStr) > 200 {
			valStr = valStr[:197] + "..."
		}
		pairs = append(pairs, argPair{key: k, val: valStr})
	}

	if len(pairs) == 0 {
		return ""
	}

	sort.Slice(pairs, func(i, j int) bool {
		return pairs[i].key < pairs[j].key
	})

	var result string
	if len(pairs) == 1 {
		result = "(" + pairs[0].val + ")"
	} else {
		var parts []string
		for i, p := range pairs {
			if i >= maxParams {
				parts = append(parts, "...")
				break
			}
			parts = append(parts, p.key+":"+p.val)
		}
		result = "(" + strings.Join(parts, ", ") + ")"
	}

	if len(result) > maxLen {
		result = result[:maxLen-4] + "...)"
	}

	return result
}
