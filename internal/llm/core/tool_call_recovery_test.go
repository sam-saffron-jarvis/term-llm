package core

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPreflightRecoveredToolCallsEdgeCases(t *testing.T) {
	t.Parallel()

	base := ToolCall{ID: "call-1", Name: "read", Arguments: json.RawMessage(`{"a":1,"b":2}`), VideoUploadID: "vid-1"}
	recovered := RecordRecoveredToolCalls(nil, []ToolCall{base}, nil)

	// Conservative opaque comparison: reordered JSON keys conflict without leaking args.
	if _, _, err := PreflightRecoveredToolCalls([]ToolCall{{
		ID: "call-1", Name: "read", Arguments: json.RawMessage(`{"b":2,"a":1}`), VideoUploadID: "vid-1",
	}}, recovered, nil); err == nil || !strings.Contains(err.Error(), "conflict") || strings.Contains(err.Error(), `"a":1`) {
		t.Fatalf("key-order mismatch err = %v", err)
	}

	// VideoUploadID affects execution, so mismatching it must conflict.
	if _, _, err := PreflightRecoveredToolCalls([]ToolCall{{
		ID: "call-1", Name: "read", Arguments: json.RawMessage(`{"a":1,"b":2}`), VideoUploadID: "vid-2",
	}}, recovered, nil); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("VideoUploadID mismatch err = %v", err)
	}

	// Reusing an ID under a different ToolMap alias for the same tool must conflict.
	tm := map[string]string{"Alias1": "read", "Alias2": "read"}
	recAlias := RecordRecoveredToolCalls(nil, []ToolCall{{ID: "call-1", Name: "Alias1", Arguments: json.RawMessage(`{}`)}}, tm)
	if _, _, err := PreflightRecoveredToolCalls([]ToolCall{{
		ID: "call-1", Name: "Alias2", Arguments: json.RawMessage(`{}`),
	}}, recAlias, tm); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("ToolMap alias mismatch err = %v", err)
	}

	// Different invalid-argument diagnostics with same sanitized "{}" must conflict.
	badArgs1, inv1 := SanitizeToolArguments(`{"secret":"ONE`, false, false, "")
	badArgs2, inv2 := SanitizeToolArguments(`{"secret":"TWO","x":1`, false, false, "")
	recBad := RecordRecoveredToolCalls(nil, []ToolCall{{ID: "bad", Name: "w", Arguments: badArgs1, InvalidArguments: inv1}}, nil)
	if _, _, err := PreflightRecoveredToolCalls([]ToolCall{{
		ID: "bad", Name: "w", Arguments: badArgs2, InvalidArguments: inv2,
	}}, recBad, nil); err == nil || !strings.Contains(err.Error(), "conflict") || strings.Contains(err.Error(), "TWO") {
		t.Fatalf("invalid-vs-invalid mismatch err = %v", err)
	}

	// Blank IDs remain fresh and non-conflicting.
	fresh, skipped, err := PreflightRecoveredToolCalls([]ToolCall{
		{ID: "", Name: "read", Arguments: json.RawMessage(`{"x":1}`)},
		{ID: "  ", Name: "read", Arguments: json.RawMessage(`{"x":2}`)},
	}, recovered, nil)
	if err != nil || skipped || len(fresh) != 2 {
		t.Fatalf("blank IDs got fresh=%d skipped=%v err=%v", len(fresh), skipped, err)
	}
}

func TestFilterSkippedFunctionCallReplayParts(t *testing.T) {
	t.Parallel()

	recovered := RecordRecoveredToolCalls(nil, []ToolCall{{ID: "call-1", Name: "tool_a"}}, nil)
	parts := []Part{
		{Type: PartProviderReplay, ProviderReplay: &ProviderReplayItem{Raw: json.RawMessage(`{"type":"reasoning","id":"rs_1"}`)}},
		{Type: PartProviderReplay, ProviderReplay: &ProviderReplayItem{Raw: json.RawMessage(`{"type":"web_search_call","call_id":"call-1"}`)}},
		{Type: PartProviderReplay, ProviderReplay: &ProviderReplayItem{Raw: json.RawMessage(`{"type":"mcp_call","call_id":"call-1"}`)}},
		{Type: PartProviderReplay, ProviderReplay: &ProviderReplayItem{Raw: json.RawMessage(`{"type":"function_call","call_id":" call-1 ","name":"tool_a","arguments":"{}"}`)}},
		{Type: PartProviderReplay, ProviderReplay: &ProviderReplayItem{Raw: json.RawMessage(`{"type":"function_call","call_id":"call-2","name":"tool_b","arguments":"{}"}`)}},
	}

	got := FilterSkippedFunctionCallReplayParts(parts, recovered)
	if len(got) != 4 {
		t.Fatalf("len(got) = %d, want 4 (only local function_call call-1 dropped)", len(got))
	}
	for _, p := range got {
		raw := string(p.ProviderReplay.Raw)
		if strings.Contains(raw, `"function_call"`) && strings.Contains(raw, "call-1") {
			t.Fatalf("skipped function_call was not filtered: %s", raw)
		}
	}
}
