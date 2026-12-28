package clibin

import (
	"bytes"
	"strings"
	"testing"
)

type claudeInputRecorder struct{ bytes.Buffer }

func (*claudeInputRecorder) Close() error { return nil }

func TestClaudeBoundaryFlushWaitsForEveryToolResult(t *testing.T) {
	const (
		start   = `{"type":"stream_event","event":{"type":"message_start"}}`
		toolA   = `{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","id":"a"}}}`
		toolB   = `{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","id":"b"}}}`
		stop    = `{"type":"stream_event","event":{"type":"message_stop"}}`
		resultA = `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"a","content":"ok"}]}}`
		resultB = `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"b","content":"ok"}]}}`
		prose   = `{"type":"user","message":{"content":"hello"}}`
	)
	for name, tc := range map[string]struct {
		lines []string
		want  int // lines read when the interrupt is sent, or 0 for never
		stale bool
	}{
		"one tool":                        {lines: []string{start, toolA, stop, resultA}, want: 4},
		"parallel tools":                  {lines: []string{start, toolA, toolB, stop, resultA, resultB}, want: 6},
		"tool finishes before message":    {lines: []string{start, toolA, resultA, toolB, stop, resultB}, want: 6},
		"all tools finish before message": {lines: []string{start, toolA, resultA, stop}, want: 4},
		"text only":                       {lines: []string{start, stop, prose}},
		"nothing left to deliver":         {lines: []string{start, toolA, stop, resultA}, stale: true},
		"only one interrupt is ever sent": {lines: []string{start, toolA, stop, resultA, start, toolB, stop, resultB}, want: 4},
	} {
		t.Run(name, func(t *testing.T) {
			p, sent := NewClaudeBinProvider("sonnet", nil), &claudeInputRecorder{}
			p.activateStreamInput(&claudeStreamInput{writer: sent})
			p.RequestBoundaryFlush(func() bool { return !tc.stale })
			var boundary claudeToolBoundary
			at := 0
			for i, line := range tc.lines {
				if boundary.observe(line) {
					p.flushAtBoundary()
				}
				if at == 0 && sent.Len() > 0 {
					at = i + 1
				}
			}
			if at != tc.want || strings.Count(sent.String(), "interrupt\"}") != min(tc.want, 1) {
				t.Fatalf("interrupt after line %d, want %d; sent %q", at, tc.want, sent.String())
			}
		})
	}
}
