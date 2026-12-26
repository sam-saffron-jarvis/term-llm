package termimage

import (
	"fmt"
	"os"
	"strings"
)

const (
	envImageProtocol  = "TERM_LLM_IMAGE_PROTOCOL"
	envImageDebug     = "TERM_LLM_IMAGE_DEBUG"
	envImageDebugFile = "TERM_LLM_IMAGE_DEBUG_FILE"
)

// DefaultEnvironment returns terminal-image relevant environment variables.
func DefaultEnvironment() Environment {
	return Environment{
		Term:           os.Getenv("TERM"),
		TermProgram:    os.Getenv("TERM_PROGRAM"),
		LCTerminal:     os.Getenv("LC_TERMINAL"),
		KittyWindowID:  os.Getenv("KITTY_WINDOW_ID"),
		ColorTerm:      os.Getenv("COLORTERM"),
		Tmux:           os.Getenv("TMUX"),
		Screen:         os.Getenv("STY"),
		Zellij:         os.Getenv("ZELLIJ") != "" || os.Getenv("ZELLIJ_SESSION_NAME") != "",
		SSH:            os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_CLIENT") != "" || os.Getenv("SSH_TTY") != "",
		ForcedProtocol: os.Getenv(envImageProtocol),
		Debug:          truthyEnv(os.Getenv(envImageDebug)),
		DebugFile:      os.Getenv(envImageDebugFile),
	}
}

func truthyEnv(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on", "debug":
		return true
	default:
		return false
	}
}

func normalizeProtocol(p Protocol) Protocol {
	switch Protocol(strings.ToLower(strings.TrimSpace(string(p)))) {
	case "", ProtocolAuto:
		return ProtocolAuto
	case ProtocolKitty:
		return ProtocolKitty
	case ProtocolITerm, "iterm2", "iterm2-inline":
		return ProtocolITerm
	case ProtocolSixel:
		return ProtocolSixel
	case ProtocolANSI, "text", "halfblock", "half-block":
		return ProtocolANSI
	case ProtocolNone, "off", "disabled", "caption":
		return ProtocolNone
	default:
		return ProtocolAuto
	}
}

func normalizeMode(m Mode) Mode {
	switch Mode(strings.ToLower(strings.TrimSpace(string(m)))) {
	case ModeViewport:
		return ModeViewport
	case ModeOneShot:
		return ModeOneShot
	case "", ModeScrollback:
		return ModeScrollback
	default:
		return ModeScrollback
	}
}

// Select chooses the rendering strategy for a request and environment.
func Select(req Request, env Environment) Strategy {
	mode := normalizeMode(req.Mode)
	requested := normalizeProtocol(req.Protocol)
	forced := normalizeProtocol(Protocol(env.ForcedProtocol))
	if forced != ProtocolAuto {
		return selectRequestedProtocol(mode, forced, true)
	}
	if requested != ProtocolAuto {
		return selectRequestedProtocol(mode, requested, false)
	}

	if mode == ModeViewport {
		if req.DirectPlacement && supportsDirectViewportKitty(env) {
			return Strategy{Protocol: ProtocolKitty, Name: "kitty-viewport-direct"}
		}
		// Generic viewport text diffs can desynchronise Kitty placeholders.
		return Strategy{Protocol: ProtocolANSI, Name: "ansi-viewport-stable"}
	}

	caps := detectCapabilities(env)
	if caps.tmux && caps.kitty {
		caps.kitty = false
	}
	if caps.kitty {
		return Strategy{Protocol: ProtocolKitty, Name: "kitty-placeholder"}
	}
	if caps.iterm {
		return Strategy{Protocol: ProtocolITerm, Name: "iterm-inline"}
	}
	if caps.sixel {
		return Strategy{Protocol: ProtocolSixel, Name: "sixel"}
	}
	return Strategy{Protocol: ProtocolANSI, Name: "ansi-fallback"}
}

// The chat compositor sends local file references (t=f). TERM alone can be
// inherited across a remote connection, multiplexer or nested terminal.
func supportsDirectViewportKitty(env Environment) bool {
	if env.SSH || env.Tmux != "" || env.Screen != "" || env.Zellij {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(env.Term)) {
	case "", "kitty", "ghostty", "xterm-kitty", "xterm-ghostty", "xterm", "xterm-color", "xterm-256color", "xterm-direct":
	default:
		return false
	}
	program := strings.ToLower(strings.TrimSpace(env.TermProgram))
	for _, name := range []string{program, strings.ToLower(strings.TrimSpace(env.LCTerminal))} {
		if name != "" && name != "kitty" && name != "ghostty" {
			return false
		}
	}
	return program != "" || strings.TrimSpace(env.KittyWindowID) != ""
}

func selectRequestedProtocol(mode Mode, protocol Protocol, forced bool) Strategy {
	nameSuffix := "requested"
	if forced {
		nameSuffix = "forced"
	}
	if mode == ModeViewport {
		switch protocol {
		case ProtocolKitty, ProtocolANSI, ProtocolNone:
			return Strategy{Protocol: protocol, Name: string(protocol) + "-" + nameSuffix}
		case ProtocolITerm, ProtocolSixel:
			return Strategy{
				Protocol: ProtocolANSI,
				Name:     "ansi-viewport-fallback",
				Warnings: []string{fmt.Sprintf("%s is not safe inside a redrawable viewport; using ansi", protocol)},
			}
		}
	}
	return Strategy{Protocol: protocol, Name: string(protocol) + "-" + nameSuffix}
}

type capabilities struct {
	kitty bool
	iterm bool
	sixel bool
	tmux  bool
}

func detectCapabilities(env Environment) capabilities {
	term := strings.ToLower(env.Term)
	termProgram := strings.ToLower(env.TermProgram)
	lcTerminal := strings.ToLower(env.LCTerminal)

	var caps capabilities
	caps.tmux = strings.TrimSpace(env.Tmux) != ""
	if strings.TrimSpace(env.KittyWindowID) != "" || strings.Contains(term, "kitty") || termProgram == "kitty" || termProgram == "ghostty" || strings.Contains(termProgram, "ghostty") {
		caps.kitty = true
	}
	if termProgram == "iterm.app" || lcTerminal == "iterm2" || termProgram == "wezterm" || strings.Contains(termProgram, "wezterm") {
		caps.iterm = true
	}
	if strings.Contains(term, "sixel") || strings.Contains(term, "mlterm") || strings.Contains(term, "foot") || strings.Contains(termProgram, "rio") {
		caps.sixel = true
	}
	return caps
}

func Debugf(env Environment, format string, args ...any) {
	debugf(env, format, args...)
}

func debugf(env Environment, format string, args ...any) {
	if !env.Debug {
		return
	}
	line := fmt.Sprintf("[term-llm image] "+format+"\n", args...)
	if path := strings.TrimSpace(env.DebugFile); path != "" {
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644); err == nil {
			_, _ = f.WriteString(line)
			_ = f.Close()
			return
		}
	}
	fmt.Fprint(os.Stderr, line)
}
