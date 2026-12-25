package debug

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	. "github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestLoggerTerminationReason(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event Event
		want  string
	}{
		{"done", Event{Type: EventDone, TerminationReason: "stop"}, "stop"},
		{"error", Event{Type: EventError, Err: fmt.Errorf("provider: %w", &stream.ResponsesIncompleteError{Reason: "max_output_tokens"})}, "max_output_tokens"},
		{"unknown", Event{Type: EventDone}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			logger, err := NewLogger(dir, "termination")
			must.NoErr(t, err)
			defer logger.Close()
			logger.LogEvent(tc.event)
			must.NoErr(t, logger.Close())
			raw, err := os.ReadFile(filepath.Join(dir, "termination.jsonl"))
			must.NoErr(t, err)
			var entry struct {
				Data map[string]any `json:"data"`
			}
			must.NoErr(t, json.Unmarshal(raw, &entry))
			got, _ := entry.Data["termination_reason"].(string)
			if got != tc.want {
				t.Fatalf("termination_reason = %q, want %q", got, tc.want)
			}
		})
	}
}
