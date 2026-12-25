package inspector

import (
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/inspect"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/ui"
)

func TestShowsCacheKeepalive(t *testing.T) {
	at := time.Date(2026, 12, 23, 14, 30, 0, 0, time.Local)
	original := now
	now = func() time.Time { return at }
	defer func() { now = original }()

	due, ended := at.Add(130*time.Second), at.Add(-26*time.Hour)
	system := session.Message{ID: 1, Role: core.RoleSystem, Parts: []core.Part{{Type: core.PartText, Text: strings.Repeat("prompt\n", 60)}}}
	m := NewWithConfig([]session.Message{system}, 60, 12, ui.DefaultStyles(), nil, &Config{ModelName: "mock", ProviderName: "mock", Keepalive: []inspect.StatRow{
		{Label: "Now", Value: "Waiting for tools"},
		{Label: "Next request", Time: &due},
		{Label: "Last wait", Value: "3 of at most 6 requests with claude-opus-5-6. The tools finished.", Time: &ended},
	}})
	m.ShowCacheKeepalive()
	view := ui.StripANSI(m.View().Content)
	for _, want := range []string{"Prompt Cache Keepalive at 14:30:00", "Now: Waiting for tools", "Next request: 14:32:10, in 2m10s", "2026-12-22 12:30:00"} {
		if !strings.Contains(view, want) {
			t.Errorf("no %q in\n%s", want, view)
		}
	}
	if strings.Contains(view, "Model Information") {
		t.Errorf("not scrolled to the section:\n%s", view)
	}
	for i, line := range m.contentLines {
		if width := len([]rune(ui.StripANSI(line))); strings.Contains(line, "at most") && width > 60 {
			t.Errorf("line %d is %d wide", i, width)
		}
	}
	// Items are found by line, so the section must count its own.
	for _, item := range m.items {
		if first := ui.StripANSI(m.contentLines[item.StartLine]); strings.Contains(first, "Keepalive") || strings.TrimSpace(first) == "" {
			t.Errorf("item %s starts at %q", item.ID, first)
		}
	}
	if m := NewWithConfig([]session.Message{system}, 60, 12, ui.DefaultStyles(), nil, nil); strings.Contains(strings.Join(m.contentLines, ""), keepaliveTitle) {
		t.Error("shows an empty section")
	}
}
