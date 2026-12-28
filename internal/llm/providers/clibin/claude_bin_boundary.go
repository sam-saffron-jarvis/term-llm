package clibin

import "encoding/json"

// claudeToolBoundary finds the moment between two of Claude Code's model calls
// when every tool of the finished message has its result stored. Ending the
// prompt there cancels no tool and loses no result.
type claudeToolBoundary struct {
	generating bool
	stored     bool // this message has at least one stored tool result
	running    map[string]struct{}
}

type claudeBoundaryLine struct {
	Type  string `json:"type"`
	Event struct {
		Type         string             `json:"type"`
		ContentBlock claudeBoundaryPart `json:"content_block"`
	} `json:"event"`
	Message struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type claudeBoundaryPart struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	ToolUseID string `json:"tool_use_id"`
}

// observe reports whether line completed a boundary.
func (b *claudeToolBoundary) observe(line string) bool {
	var msg claudeBoundaryLine
	if json.Unmarshal([]byte(line), &msg) != nil {
		return false
	}
	switch msg.Type {
	case "stream_event":
		switch msg.Event.Type {
		case "message_start":
			b.generating, b.stored = true, false
			b.running = map[string]struct{}{}
		case "content_block_start":
			if part := msg.Event.ContentBlock; part.Type == "tool_use" && b.running != nil {
				b.running[part.ID] = struct{}{}
			}
		case "message_stop":
			// Claude Code can run a tool while the same message is still
			// streaming, so the last result may already be in.
			b.generating = false
			return b.stored && len(b.running) == 0
		}
	case "user":
		var parts []claudeBoundaryPart
		if json.Unmarshal(msg.Message.Content, &parts) != nil {
			return false
		}
		added := false
		for _, part := range parts {
			if _, ok := b.running[part.ToolUseID]; ok && part.Type == "tool_result" {
				delete(b.running, part.ToolUseID)
				added, b.stored = true, true
			}
		}
		return added && !b.generating && len(b.running) == 0
	}
	return false
}

// RequestBoundaryFlush ends the prompt at the next tool boundary if wanted still
// returns true there. It uses the control channel because Claude models rightly
// refuse the shared text notice: that is an instruction inside a tool result.
func (p *ClaudeBinProvider) RequestBoundaryFlush(wanted func() bool) {
	p.boundaryFlush.Store(&wanted)
}

// ClearInlineFlush drops both kinds of flush at a provider-turn boundary.
func (p *ClaudeBinProvider) ClearInlineFlush() { p.clearInlineFlush() }

func (p *ClaudeBinProvider) clearInlineFlush() {
	p.boundaryFlush.Store(nil)
	p.cliToolBridgeState.clearInlineFlush()
}

func (p *ClaudeBinProvider) flushAtBoundary() {
	wanted := p.boundaryFlush.Swap(nil)
	if wanted != nil && (*wanted)() && !p.sendNativeInterrupt() {
		p.boundaryFlush.CompareAndSwap(nil, wanted)
	}
}
