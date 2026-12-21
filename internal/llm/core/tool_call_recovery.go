package core

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
)

// RecoveredToolCallIdentity is a bounded, comparable fingerprint of an async
// tool call seen in a committed recovery batch within a single Engine.Stream
// run. Membership tracks batch-level recovery identity rather than proving that
// every call in a mixed batch executed locally, and assumes providers emit
// stable per-run explicit IDs (resetting counters across responses is ambiguous).
// It hashes raw opaque argument bytes without JSON semantic normalization so
// unbounded payloads are not retained in run-level state.
type RecoveredToolCallIdentity struct {
	name          string
	resolvedName  string
	namespace     string
	childName     string
	caller        string
	videoUploadID string
	argsHash      [sha256.Size]byte
	argsLen       int
	invalid       bool
	invalidHash   [sha256.Size]byte
}

func newRecoveredToolCallIdentity(call ToolCall, toolMap map[string]string) RecoveredToolCallIdentity {
	resolvedName := call.Name
	if mapped, ok := toolMap[call.Name]; ok {
		resolvedName = mapped
	}
	id := RecoveredToolCallIdentity{
		name:          call.Name,
		resolvedName:  resolvedName,
		namespace:     call.Namespace,
		childName:     call.ChildName,
		caller:        call.Caller,
		videoUploadID: call.VideoUploadID,
		argsHash:      sha256.Sum256(call.Arguments),
		argsLen:       len(call.Arguments),
	}
	if call.InvalidArguments != nil {
		id.invalid = true
		id.invalidHash = hashInvalidToolArguments(call.InvalidArguments)
	}
	return id
}

func hashInvalidToolArguments(info *InvalidToolArguments) [sha256.Size]byte {
	h := sha256.New()
	fmt.Fprintf(h, "%d:%s|%d|%d|%d|%d:%s|%t|%d:%s",
		len(info.ParseError), info.ParseError,
		info.ParseOffset, info.RawBytes, info.RawRunes,
		len(info.TailSnippet), info.TailSnippet,
		info.Truncated,
		len(info.IncompleteReason), info.IncompleteReason,
	)
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return sum
}

// PreflightRecoveredToolCalls validates a whole recovery batch before any fresh
// tool call executes or is journaled. Within one run's committed-recovery scope
// (surviving normal turn advances without modifying ordinary successful turns,
// assuming stable per-run explicit IDs):
//   - explicit IDs already in recovered are skipped only when their identity
//     matches exactly;
//   - identical duplicate explicit IDs within the same batch are deduped;
//   - any reused explicit ID with a different identity (across recovery or
//     within the batch) returns a terminal conflict error (separate from any
//     transport cause, without printing arguments) before preceding fresh work.
//
// It returns the ordered fresh calls to execute and whether any call was skipped
// as already recovered.
func PreflightRecoveredToolCalls(calls []ToolCall, recovered map[string]RecoveredToolCallIdentity, toolMap map[string]string) ([]ToolCall, bool, error) {
	fresh := make([]ToolCall, 0, len(calls))
	var seenInBatch map[string]RecoveredToolCallIdentity
	if len(calls) > 1 {
		seenInBatch = make(map[string]RecoveredToolCallIdentity, len(calls))
	}
	var skipped bool
	for _, call := range calls {
		id := strings.TrimSpace(call.ID)
		if id == "" {
			fresh = append(fresh, call)
			continue
		}
		identity := newRecoveredToolCallIdentity(call, toolMap)
		if prev, ok := recovered[id]; ok {
			if prev != identity {
				return nil, false, fmt.Errorf("recovered tool call ID %q conflict: reused with different tool call identity", id)
			}
			skipped = true
			continue
		}
		if first, ok := seenInBatch[id]; ok {
			if first != identity {
				return nil, false, fmt.Errorf("recovered tool call ID %q conflict: reused with different tool call identity", id)
			}
			continue
		}
		if seenInBatch != nil {
			seenInBatch[id] = identity
		}
		fresh = append(fresh, call)
	}
	return fresh, skipped, nil
}

// RecordRecoveredToolCalls records all fresh async calls from a committed
// recovery batch in the run-scoped map keyed by trimmed explicit call ID.
// Recording marks batch-level recovery identity rather than local execution.
func RecordRecoveredToolCalls(recovered map[string]RecoveredToolCallIdentity, calls []ToolCall, toolMap map[string]string) map[string]RecoveredToolCallIdentity {
	for _, call := range calls {
		id := strings.TrimSpace(call.ID)
		if id == "" {
			continue
		}
		if recovered == nil {
			recovered = make(map[string]RecoveredToolCallIdentity, len(calls))
		}
		recovered[id] = newRecoveredToolCallIdentity(call, toolMap)
	}
	return recovered
}

// FilterSkippedFunctionCallReplayParts omits local Responses "function_call"
// replay items whose trimmed call_id was already committed by an earlier
// recovery in this run, preserving server-side replay items.
func FilterSkippedFunctionCallReplayParts(parts []Part, recovered map[string]RecoveredToolCallIdentity) []Part {
	if len(parts) == 0 || len(recovered) == 0 {
		return parts
	}
	var item struct {
		Type   string `json:"type"`
		CallID string `json:"call_id"`
	}
	out := make([]Part, 0, len(parts))
	for _, part := range parts {
		item.Type, item.CallID = "", ""
		if part.Type == PartProviderReplay && part.ProviderReplay != nil && json.Unmarshal(part.ProviderReplay.Raw, &item) == nil {
			if strings.TrimSpace(item.Type) == "function_call" {
				if _, ok := recovered[strings.TrimSpace(item.CallID)]; ok {
					continue
				}
			}
		}
		out = append(out, part)
	}
	return out
}
