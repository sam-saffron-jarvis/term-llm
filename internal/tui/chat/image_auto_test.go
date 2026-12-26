package chat

import (
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/ui"
)

func TestChatImageProtocolAtFrameBoundary(t *testing.T) {
	for _, key := range []string{"TERM_PROGRAM", "LC_TERMINAL", "TMUX", "STY", "ZELLIJ", "ZELLIJ_SESSION_NAME", "SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY", "TERM_LLM_IMAGE_PROTOCOL"} {
		t.Setenv(key, "")
	}
	t.Setenv("TERM", "xterm-kitty")
	t.Setenv("KITTY_WINDOW_ID", "1")
	path := writeChatTestPNG(t)
	for _, tt := range []struct {
		name, key, value string
		native, blocks   bool
	}{
		{"local", "TERM_LLM_IMAGE_PROTOCOL", "auto", true, false},
		{"multiplexer", "TMUX", "session", false, true},
		{"remote", "SSH_CONNECTION", "remote", false, true},
		{"forced text", "TERM_LLM_IMAGE_PROTOCOL", "ansi", false, true},
		{"caption only", "TERM_LLM_IMAGE_PROTOCOL", "none", false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(tt.key, tt.value)
			m := newTestChatModel(true)
			m.width, m.height = 180, 30
			m.tracker = ui.NewToolTracker()
			m.tracker.AddImageSegment(path)
			m.streaming = true
			m.bumpContentVersion()
			v := m.View()
			if !strings.Contains(v.Content, "Generated image:") || strings.Contains(v.Content, viewportImageMarkerPrefix) || strings.Contains(v.Content, "\x1b_G") || strings.Contains(v.Content, "\U0010eeee") {
				t.Fatalf("missing caption or leaked image controls in viewport: %q", v.Content)
			}
			if strings.Contains(v.Content, "▀") != tt.blocks {
				t.Fatalf("expected ANSI preview=%v in %q", tt.blocks, v.Content)
			}
			if tt.native {
				if !strings.Contains(v.PostFrame, "a=t") || !strings.Contains(v.PostFrame, "a=p") || len(m.ownedKittyImageIDs) != 1 {
					t.Fatalf("want one direct upload and placement, got %q, owned=%v", v.PostFrame, m.ownedKittyImageIDs)
				}
			} else if v.PostFrame != "" {
				t.Fatalf("unexpected image escapes: %q", v.PostFrame)
			}
		})
	}
}
