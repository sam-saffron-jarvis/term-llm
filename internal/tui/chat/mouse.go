package chat

import (
	"math"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

func (m *Model) applyFooterLayout(startY int, layout footerLayout) {
	m.queueComposerPostFrameImages(startY, layout.imagePlacements)
	m.textareaBoundsValid = false

	textareaHeight := layout.textareaHeight
	if textareaHeight <= 0 {
		return
	}

	textareaWidth := m.textarea.Width()
	if textareaWidth <= 0 {
		textareaWidth = m.width
	}
	if textareaWidth <= 0 {
		textareaWidth = 1
	}

	m.textareaTopY = startY + layout.textareaOffsetY
	m.textareaBottomY = m.textareaTopY + textareaHeight - 1
	m.textareaLeftX = 0
	m.textareaPromptWidth = lipgloss.Width(m.textarea.Prompt)
	m.textareaRightX = m.textareaLeftX + m.textareaPromptWidth + textareaWidth - 1

	m.textareaBoundsValid = true
}

func isHorizontalViewportScroll(msg tea.MouseMsg) bool {
	wheel, ok := msg.(tea.MouseWheelMsg)
	if !ok {
		return false
	}
	mouse := wheel.Mouse()
	switch mouse.Button {
	case tea.MouseWheelLeft, tea.MouseWheelRight:
		return true
	case tea.MouseWheelUp, tea.MouseWheelDown:
		return mouse.Mod&tea.ModShift != 0
	default:
		return false
	}
}

func (m *Model) handleTextareaMouse(msg tea.MouseMsg) bool {
	if !m.textareaBoundsValid {
		return false
	}
	mouse := msg.Mouse()
	if mouse.Button != tea.MouseLeft {
		return false
	}
	switch msg.(type) {
	case tea.MouseClickMsg, tea.MouseMotionMsg:
	default:
		return false
	}
	if mouse.Mod&tea.ModShift != 0 {
		return false
	}
	if mouse.Y < m.textareaTopY || mouse.Y > m.textareaBottomY {
		return false
	}
	if mouse.X < m.textareaLeftX || mouse.X > m.textareaRightX {
		return false
	}

	relX := mouse.X - m.textareaLeftX
	relY := mouse.Y - m.textareaTopY
	pos := m.textarea.PositionAt(relX, relY)

	m.selectedImage = -1
	m.textarea.Focus()
	m.textarea.BeginSelection(relX, relY)
	m.textarea.EndSelection()
	if pos.Col > 0 && pos == m.textarea.PositionAt(0, relY+1) &&
		pos != m.textarea.PositionAt(math.MaxInt, relY+1) {
		// Clicking the blank right edge of a wrapped row maps to the first
		// column of the next visual row; step back one grapheme to stay on relY.
		m.textarea.SetCursorColumn(pos.Col - 1)
	} else if m.textarea.LineCount() > 0 {
		m.textarea.SetCursorColumn(m.textarea.Column())
	}
	if m.mentionPopup.IsVisible() {
		m.hideMentionPopup()
	}
	m.updateEmojiPopup()

	return true
}
