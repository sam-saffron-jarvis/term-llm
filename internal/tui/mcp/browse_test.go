package mcp

import (
	"strings"
	"testing"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/term-llm/term-llm/internal/mcp"
)

func TestUpdate_PasteMsgUpdatesFilterInput(t *testing.T) {
	m := New("")

	updated, cmd := m.Update(tea.PasteMsg{Content: "filesystem"})
	m = updated.(*Model)

	if got := m.input.Value(); got != "filesystem" {
		t.Fatalf("expected pasted filter input, got %q", got)
	}
	if got := m.filterText; got != "filesystem" {
		t.Fatalf("expected pasted filter text, got %q", got)
	}
	if cmd == nil {
		t.Fatal("expected debounce command after pasted filter input")
	}
}

func TestView_DescriptionTruncationWidthAndUTF8Safe(t *testing.T) {
	ascii := strings.Repeat("a", 200)
	tests := []struct {
		name  string
		desc  string
		width int
	}{
		{"width zero", ascii, 0},
		{"width 8", ascii, 8},
		{"width 9", ascii, 9},
		{"multibyte at 80", strings.Repeat("a", 70) + strings.Repeat("é", 40), 80},
		{"wide CJK at 24", strings.Repeat("日", 30), 24},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := New("")
			m.servers = []mcp.RegistryServerWrapper{{
				Server: mcp.RegistryServer{Name: "demo", Description: tt.desc},
			}}
			updated, _ := m.Update(tea.WindowSizeMsg{Width: tt.width, Height: 24})
			view := updated.(*Model).View().Content
			if !utf8.ValidString(view) || strings.ContainsRune(view, utf8.RuneError) {
				t.Fatalf("View produced invalid UTF-8: %q", view)
			}
			for _, line := range strings.Split(ansi.Strip(view), "\n") {
				if strings.HasPrefix(line, "    ") && tt.width >= 6 {
					if got := ansi.StringWidth(line); got > tt.width {
						t.Fatalf("description line width = %d, want <= %d (%q)", got, tt.width, line)
					}
				}
			}
		})
	}
}
