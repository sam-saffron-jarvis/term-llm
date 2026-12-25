package chat

import (
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/ui"
)

type scriptCellsTickMsg ui.ScriptCellsTick
type scriptCellsStartMsg struct{}

func (m *Model) appendScriptStatusSegment(segments []statusSegment, styles statusLineStyles) []statusSegment {
	if full, compact := m.scriptStatus.Text(styles.muted); full != "" {
		return append(segments, statusSegment{text: full, compact: compact, priority: 14})
	}
	return segments
}

func (m *Model) handleScriptCellsTick(msg scriptCellsTickMsg) tea.Cmd {
	if !m.scriptStatus.AcceptTick(ui.ScriptCellsTick(msg)) {
		return nil
	}
	return m.refreshScriptStatus()
}

func (m *Model) refreshScriptStatus() tea.Cmd {
	if tick, ok := m.scriptStatus.Refresh(m.codeModeCells(m.SessionID())); ok {
		return m.presentationTick(time.Second, func(time.Time) tea.Msg { return scriptCellsTickMsg(tick) })
	}
	return nil
}

// Observe scope changes at the Update boundary, including replaceEngine and
// switches that replace the entire model rather than updating it in place.
func (m *Model) syncScriptStatus(next tea.Model, msg tea.Msg, id string, eng *engine.Engine) tea.Cmd {
	visible, ok := next.(*Model)
	if !ok {
		return nil
	}
	if visible != m || id != visible.SessionID() || eng != visible.engine {
		visible.scriptStatus.Reset()
		return visible.refreshScriptStatus()
	}
	switch msg.(type) {
	case scriptCellsStartMsg, ReloadResumeMsg:
		return m.refreshScriptStatus()
	}
	return nil
}
