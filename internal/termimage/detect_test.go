package termimage

import "testing"

func TestDirectViewportSelection(t *testing.T) {
	req := Request{Mode: ModeViewport, DirectPlacement: true}
	for _, tt := range []struct {
		name string
		env  Environment
		want Protocol
	}{
		{"kitty", Environment{KittyWindowID: "1", Term: "xterm-kitty"}, ProtocolKitty},
		{"ghostty", Environment{TermProgram: "Ghostty", Term: "xterm-ghostty"}, ProtocolKitty},
		{"generic term", Environment{TermProgram: "kitty", Term: "xterm-256color"}, ProtocolKitty},
		{"term alone", Environment{Term: "xterm-kitty"}, ProtocolANSI},
		{"stale window ID", Environment{TermProgram: "vscode", KittyWindowID: "1"}, ProtocolANSI},
		{"conflicting terminal", Environment{LCTerminal: "iTerm2", TermProgram: "ghostty"}, ProtocolANSI},
		{"dumb", Environment{Term: "dumb", KittyWindowID: "1"}, ProtocolANSI},
		{"ssh", Environment{TermProgram: "ghostty", SSH: true}, ProtocolANSI},
		{"screen", Environment{Screen: "session", KittyWindowID: "1"}, ProtocolANSI},
		{"screen term", Environment{Term: "screen-256color", KittyWindowID: "1"}, ProtocolANSI},
		{"tmux term", Environment{Term: "tmux-256color", TermProgram: "ghostty"}, ProtocolANSI},
		{"zellij", Environment{Zellij: true, TermProgram: "ghostty"}, ProtocolANSI},
		{"forced kitty", Environment{Tmux: "session", ForcedProtocol: "kitty"}, ProtocolKitty},
		{"unsafe override", Environment{TermProgram: "kitty", ForcedProtocol: "sixel"}, ProtocolANSI},
	} {
		if got := Select(req, tt.env).Protocol; got != tt.want {
			t.Errorf("%s: got %s, want %s", tt.name, got, tt.want)
		}
	}
}
