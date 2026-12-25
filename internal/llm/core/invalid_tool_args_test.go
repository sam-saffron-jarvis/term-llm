package core

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestSanitizeToolArguments(t *testing.T) {
	t.Run("valid JSON passes through untouched", func(t *testing.T) {
		raw := `{"path":"a.txt","content":"hello"}`
		got, invalid := SanitizeToolArguments(raw, false, false, "")
		if invalid != nil {
			t.Fatalf("unexpected invalid diagnostic: %+v", invalid)
		}
		if string(got) != raw {
			t.Fatalf("args = %q, want %q", got, raw)
		}
	})

	t.Run("empty allowed normalizes to empty object", func(t *testing.T) {
		got, invalid := SanitizeToolArguments("   ", true, false, "")
		if invalid != nil {
			t.Fatalf("unexpected invalid diagnostic: %+v", invalid)
		}
		if string(got) != "{}" {
			t.Fatalf("args = %q, want {}", got)
		}
	})

	t.Run("empty disallowed produces diagnostic", func(t *testing.T) {
		got, invalid := SanitizeToolArguments("", false, false, "")
		if string(got) != "{}" || !json.Valid(got) {
			t.Fatalf("sanitized args = %q, want valid {}", got)
		}
		if invalid == nil || !strings.Contains(invalid.ParseError, "empty arguments") {
			t.Fatalf("invalid = %+v, want empty arguments error", invalid)
		}
	})

	t.Run("oversized truncated JSON produces bounded safe tail snippet", func(t *testing.T) {
		hugePrefix := strings.Repeat("<div>chunk</div>", 3000)
		tailMarker := `<div class="final-section"><h2>Summary`
		raw := `{"path":"report.html","content":"` + hugePrefix + tailMarker
		got, invalid := SanitizeToolArguments(raw, false, true, "max_output_tokens")
		if string(got) != "{}" || !json.Valid(got) {
			t.Fatalf("sanitized args = %q, want valid {}", got)
		}
		if invalid == nil {
			t.Fatal("expected InvalidToolArguments diagnostic")
		}
		if invalid.RawBytes != len(raw) || invalid.RawRunes != len(raw) {
			t.Fatalf("size = %d/%d, want %d", invalid.RawBytes, invalid.RawRunes, len(raw))
		}
		if !invalid.Truncated || invalid.IncompleteReason != "max_output_tokens" {
			t.Fatalf("truncation metadata = %+v", invalid)
		}
		if invalid.ParseError == "" || invalid.ParseOffset == 0 {
			t.Fatalf("expected parse error and offset, got %+v", invalid)
		}
		if !strings.Contains(invalid.TailSnippet, "final-section") {
			t.Fatalf("tail snippet %q missing broken tail", invalid.TailSnippet)
		}
		if len(invalid.TailSnippet) > 400 {
			t.Fatalf("tail snippet too long (%d bytes): %s", len(invalid.TailSnippet), invalid.TailSnippet)
		}
	})

	t.Run("mid-payload syntax error captures window near offset and handles invalid UTF-8", func(t *testing.T) {
		raw := `{"a":"` + strings.Repeat("x", 500) + "\xff\x00" + `"bad":"` + strings.Repeat("y", 500) + `"}`
		got, invalid := SanitizeToolArguments(raw, true, false, "")
		if string(got) != "{}" || !json.Valid(got) {
			t.Fatalf("sanitized args = %q, want valid {}", got)
		}
		if invalid == nil || invalid.ParseOffset == 0 {
			t.Fatalf("expected parse error with offset, got %+v", invalid)
		}
		if len(invalid.TailSnippet) == 0 || len(invalid.TailSnippet) > 400 {
			t.Fatalf("unexpected snippet length %d: %s", len(invalid.TailSnippet), invalid.TailSnippet)
		}
	})

	t.Run("valid JSON marked truncated still rejected safely", func(t *testing.T) {
		got, invalid := SanitizeToolArguments(`{"path":"a.txt"}`, true, true, "max_output_tokens")
		if string(got) != "{}" {
			t.Fatalf("sanitized args = %q, want {}", got)
		}
		if invalid == nil || !invalid.Truncated || invalid.IncompleteReason != "max_output_tokens" {
			t.Fatalf("invalid = %+v", invalid)
		}
	})
}

func TestFormatInvalidToolArgumentsError(t *testing.T) {
	_, info := SanitizeToolArguments(`{"path":"index.html","content":"<html><body>unterminated`, false, true, "max_output_tokens")
	msg := FormatInvalidToolArgumentsError("write_file", info, "")

	for _, want := range []string{
		`write_file`,
		`not executed`,
		`invalid JSON`,
		`Parse error:`,
		`byte offset`,
		`Payload size:`,
		`max_output_tokens`,
		`Tail near failure:`,
		`unterminated`,
		`split it into smaller pieces`,
		`Do not re-send the same oversized payload`,
	} {
		if !strings.Contains(strings.ToLower(msg), strings.ToLower(want)) {
			t.Errorf("corrective message missing %q:\n%s", want, msg)
		}
	}

	// Termination reason fallback when provider reported truncation at EventDone (e.g. Anthropic max_tokens).
	_, nonTrunc := SanitizeToolArguments(`{"content":"cut off`, true, false, "")
	msgWithTerm := FormatInvalidToolArgumentsError("write_file", nonTrunc, "max_tokens")
	if !strings.Contains(msgWithTerm, "max_tokens") || !strings.Contains(msgWithTerm, "truncated/incomplete") {
		t.Fatalf("expected terminationReason fallback in message:\n%s", msgWithTerm)
	}
}

func TestToolCallWithInvalidArgumentsMarshalsCleanly(t *testing.T) {
	call := ToolCall{
		ID:        "call_1",
		Name:      "write_file",
		Arguments: json.RawMessage(`{"path":"broken`),
	}
	NormalizeToolCallArguments(&call)
	if call.InvalidArguments == nil {
		t.Fatal("expected NormalizeToolCallArguments to populate InvalidArguments")
	}
	if string(call.Arguments) != "{}" {
		t.Fatalf("Arguments = %q, want {}", call.Arguments)
	}
	part := Part{Type: PartToolCall, ToolCall: &call}
	encoded, err := json.Marshal([]Part{part})
	must.NoErr(t, err, "json.Marshal(parts) failed")
	if strings.Contains(string(encoded), "InvalidArguments") {
		t.Fatalf("transient InvalidArguments leaked into JSON: %s", encoded)
	}
	if !json.Valid(encoded) {
		t.Fatalf("marshaled parts not valid JSON: %s", encoded)
	}
}
