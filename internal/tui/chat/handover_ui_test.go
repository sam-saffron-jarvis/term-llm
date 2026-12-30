package chat

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestHandoverPreviewBackspaceRemovesOneRune(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"empty", "", ""},
		{"ascii", "cafe", "caf"},
		{"accented", "café", "caf"},
		{"cjk", "日本", "日"},
		{"emoji", "go🚀", "go"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newTestChatModel(false)
			m.handoverPreview = newHandoverPreviewModel("doc", "developer", "", 80, m.styles)
			m.handoverPreview.editing = true
			if tt.input != "" {
				m.Update(tea.PasteMsg{Content: tt.input})
			}
			m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
			if got := m.handoverPreview.Instructions(); got != tt.want {
				t.Fatalf("instructions = %q, want %q", got, tt.want)
			}
		})
	}
}
