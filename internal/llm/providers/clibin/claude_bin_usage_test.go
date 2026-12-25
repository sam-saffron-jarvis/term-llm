package clibin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func claudeUsageJSON(u core.Usage) string {
	return fmt.Sprintf(`{"input_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d,"output_tokens":%d}`,
		u.InputTokens, u.CachedInputTokens, u.CacheWriteTokens, u.OutputTokens)
}

// claudeStreamedCallLines is one model call as Claude Code 2.1 prints it with
// --include-partial-messages: the raw API stream events around an assistant
// line that repeats message_start's usage, where output is only a placeholder.
func claudeStreamedCallLines(id string, final core.Usage) []string {
	start := final
	start.OutputTokens = 1
	event := func(body string) string {
		return `{"type":"stream_event","parent_tool_use_id":null,"event":` + body + `}`
	}
	return []string{
		event(`{"type":"message_start","message":{"id":"` + id + `","model":"claude-opus-5-5","usage":` + claudeUsageJSON(start) + `}}`),
		event(`{"type":"content_block_delta","delta":{"type":"text_delta","text":"x"}}`),
		`{"type":"assistant","parent_tool_use_id":null,"message":{"id":"` + id + `","model":"claude-opus-5-5","content":[{"type":"text","text":"x"}],"usage":` + claudeUsageJSON(start) + `}}`,
		event(`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":` + claudeUsageJSON(final) + `}`),
		event(`{"type":"message_stop"}`),
	}
}

func claudeResultUsageLine(subtype string, total core.Usage) string {
	return `{"type":"result","subtype":"` + subtype + `","is_error":false,"result":"done","usage":` + claudeUsageJSON(total) + `}`
}

// dispatchClaudeUsage feeds lines through the provider's dispatcher and returns
// the live checkpoints and the untouched final usage.
func dispatchClaudeUsage(t *testing.T, lines []string) (incremental []core.Usage, terminal *core.Usage) {
	t.Helper()
	p := NewClaudeBinProvider("opus", nil)
	events := make(chan core.Event, 4*len(lines)+4)
	lineCh := make(chan string, len(lines))
	for _, line := range lines {
		lineCh <- line
	}
	close(lineCh)
	terminal, _, _, err := p.dispatchClaudeEvents(context.Background(), lineCh, make(chan claudeToolRequest), false, eventSender{ctx: context.Background(), ch: events}, false)
	must.NoErr(t, err, "dispatch")
	close(events)
	for ev := range events {
		if ev.Type == core.EventUsageCheckpoint {
			incremental = append(incremental, *ev.Use)
		}
	}
	return incremental, terminal
}

func TestClaudeBinReportsUsagePerAPICall(t *testing.T) {
	calls := []core.Usage{
		{InputTokens: 2, CachedInputTokens: 12597, CacheWriteTokens: 12915, OutputTokens: 61},
		{InputTokens: 2, CachedInputTokens: 25512, CacheWriteTokens: 78, OutputTokens: 80},
		{InputTokens: 2, CachedInputTokens: 25590, CacheWriteTokens: 78, OutputTokens: 43},
	}
	result := core.Usage{InputTokens: 6, CachedInputTokens: 63699, CacheWriteTokens: 13071, OutputTokens: 184}
	var lines []string
	for i, call := range calls {
		lines = append(lines, claudeStreamedCallLines(fmt.Sprintf("msg_%d", i+1), call)...)
	}
	lines = append(lines, claudeResultUsageLine("success", result))

	incremental, terminal := dispatchClaudeUsage(t, lines)
	if len(incremental) != len(calls) {
		t.Fatalf("usage events while streaming = %+v, want one per model call", incremental)
	}
	for i, want := range calls {
		if incremental[i] != want {
			t.Errorf("call %d usage = %+v, want %+v", i+1, incremental[i], want)
		}
	}
	if terminal == nil || *terminal != result {
		t.Errorf("final usage = %+v, want the full result %+v", terminal, result)
	}
}

// A CLI that sends no stream events still reports each call's prompt counters
// on its assistant lines; the output it only placeholders arrives at the end.
func TestClaudeBinReportsUsageFromAssistantLines(t *testing.T) {
	result := core.Usage{InputTokens: 6, CachedInputTokens: 63699, CacheWriteTokens: 13071, OutputTokens: 184}
	incremental, terminal := dispatchClaudeUsage(t, []string{
		claudeAssistantUsageLine("msg_1", "", 2, 12597, 12915),
		claudeAssistantUsageLine("msg_1", "", 2, 12597, 12915), // second content block of the same call
		claudeAssistantUsageLine("msg_side", "toolu_1", 2, 900000, 0),
		`{"type":"assistant","message":{"id":"msg_synthetic","model":"<synthetic>","usage":{"input_tokens":100}}}`,
		claudeAssistantUsageLine("msg_2", "", 2, 25512, 78),
		claudeAssistantUsageLine("msg_3", "", 2, 25590, 78),
		claudeResultUsageLine("success", result),
	})
	want := []core.Usage{
		{InputTokens: 2, CachedInputTokens: 12597, CacheWriteTokens: 12915, OutputTokens: 16},
		{InputTokens: 2, CachedInputTokens: 25512, CacheWriteTokens: 78, OutputTokens: 16},
		{InputTokens: 2, CachedInputTokens: 25590, CacheWriteTokens: 78, OutputTokens: 16},
	}
	if len(incremental) != len(want) {
		t.Fatalf("usage events while streaming = %+v, want one per message id", incremental)
	}
	for i := range want {
		if incremental[i] != want[i] {
			t.Errorf("call %d usage = %+v, want %+v", i+1, incremental[i], want[i])
		}
	}
	if terminal == nil || *terminal != result {
		t.Errorf("final usage = %+v, want the full result %+v", terminal, result)
	}
}

func TestClaudeBinCheckpointsPreserveResult(t *testing.T) {
	call := core.Usage{InputTokens: 3, CachedInputTokens: 100, CacheWriteTokens: 40, OutputTokens: 20}
	started := claudeStreamedCallLines("msg_cut", core.Usage{InputTokens: 9, CachedInputTokens: 900, OutputTokens: 90})
	for _, tc := range []struct {
		name            string
		lines           []string
		result          core.Usage
		wantIncremental []core.Usage
	}{
		{
			// Older CLIs and error results: the result is the only usage there is.
			name:   "no per-call usage",
			lines:  []string{`{"type":"assistant","message":{"content":[{"type":"text","text":"x"}]}}`},
			result: core.Usage{InputTokens: 11, CachedInputTokens: 5, OutputTokens: 7},
		},
		{
			name:            "result counts a call the stream did not finish",
			lines:           append(claudeStreamedCallLines("msg_1", call), started[:2]...),
			result:          core.Usage{InputTokens: 12, CachedInputTokens: 1000, CacheWriteTokens: 40, OutputTokens: 25},
			wantIncremental: []core.Usage{call},
		},
		{
			name: "cut-off response is left to the result",
			lines: append(append(claudeStreamedCallLines("msg_1", call), started[:4]...),
				`{"type":"stream_event","parent_tool_use_id":null,"abandonedBlocks":{"apiMessageId":"msg_cut","fromBlockIndex":0},"event":{"type":"message_stop"}}`),
			result:          call,
			wantIncremental: []core.Usage{call},
		},
		{
			// A repeat with updated counters sends only the growth.
			name: "repeated message id reports what grew",
			lines: []string{
				claudeAssistantUsageLine("msg_1", "", 2, 100, 40),
				`{"type":"assistant","message":{"id":"msg_1","usage":{"input_tokens":2,"cache_read_input_tokens":100,"cache_creation_input_tokens":40,"output_tokens":50}}}`,
			},
			result:          core.Usage{InputTokens: 2, CachedInputTokens: 100, CacheWriteTokens: 40, OutputTokens: 50},
			wantIncremental: []core.Usage{{InputTokens: 2, CachedInputTokens: 100, CacheWriteTokens: 40, OutputTokens: 16}, {OutputTokens: 34}},
		},
		{
			name:            "smaller result remains authoritative for the public event",
			lines:           claudeStreamedCallLines("msg_1", call),
			result:          core.Usage{InputTokens: 1, CachedInputTokens: 100, CacheWriteTokens: 40, OutputTokens: 50},
			wantIncremental: []core.Usage{call},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			incremental, terminal := dispatchClaudeUsage(t, append(tc.lines, claudeResultUsageLine("error_max_turns", tc.result)))
			if len(incremental) != len(tc.wantIncremental) {
				t.Fatalf("usage events while streaming = %+v, want %+v", incremental, tc.wantIncremental)
			}
			for i := range tc.wantIncremental {
				if incremental[i] != tc.wantIncremental[i] {
					t.Errorf("call %d usage = %+v, want %+v", i+1, incremental[i], tc.wantIncremental[i])
				}
			}
			if terminal == nil || *terminal != tc.result {
				t.Errorf("final usage = %+v, want the full result %+v", terminal, tc.result)
			}
		})
	}
}

// The whole path through a Claude Code process: each call's usage is sent when
// that call ends, between the output around it, and the ordinary aggregate
// usage still follows the process.
func TestClaudeBinCommandSendsUsageAsEachCallEnds(t *testing.T) {
	first := core.Usage{InputTokens: 2, CachedInputTokens: 12597, CacheWriteTokens: 12915, OutputTokens: 61}
	second := core.Usage{InputTokens: 2, CachedInputTokens: 25512, CacheWriteTokens: 78, OutputTokens: 80}
	result := core.Usage{InputTokens: 4, CachedInputTokens: 38109, CacheWriteTokens: 12993, OutputTokens: 146}
	lines := append(claudeStreamedCallLines("msg_1", first), claudeStreamedCallLines("msg_2", second)...)
	lines = append(lines, claudeResultUsageLine("success", result))
	binDir := t.TempDir()
	script := "#!/bin/sh\nIFS= read -r _\ncat <<'STREAM'\n" + strings.Join(lines, "\n") + "\nSTREAM\n"
	must.NoErr(t, os.WriteFile(filepath.Join(binDir, "claude"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	events := make(chan core.Event, 64)
	must.NoErr(t, NewClaudeBinProvider("sonnet", nil).runClaudeCommand(ctx, nil, "", "prompt", "", false, eventSender{ctx: ctx, ch: events}, true, false), "runClaudeCommand")
	close(events)
	var order []string
	var usage []core.Usage
	for ev := range events {
		switch ev.Type {
		case core.EventTextDelta:
			order = append(order, "text")
		case core.EventUsageCheckpoint:
			order = append(order, "checkpoint")
			usage = append(usage, *ev.Use)
		case core.EventUsage:
			order = append(order, "usage")
			usage = append(usage, *ev.Use)
		}
	}
	if got, want := strings.Join(order, " "), "text checkpoint text checkpoint usage"; got != want {
		t.Fatalf("event order = %q, want %q", got, want)
	}
	want := []core.Usage{first, second, result}
	for i := range want {
		if usage[i] != want[i] {
			t.Errorf("usage event %d = %+v, want %+v", i+1, usage[i], want[i])
		}
	}
}
