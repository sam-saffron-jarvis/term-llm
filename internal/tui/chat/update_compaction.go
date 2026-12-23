package chat

import (
	"context"
	"errors"
	"fmt"

	tea "charm.land/bubbletea/v2"
	"github.com/term-llm/term-llm/internal/session"
)

func (m *Model) handleCompactDone(msg compactDoneMsg) (tea.Model, tea.Cmd) {
	m.streaming = false
	m.phase = "Thinking"
	m.releaseStreamCancelFunc()
	if msg.err != nil {
		if errors.Is(msg.err, context.Canceled) || errors.Is(msg.err, context.DeadlineExceeded) {
			return m.showFooterMuted("Compaction cancelled.")
		}
		return m.showFooterError(fmt.Sprintf("Compaction failed: %v", msg.err))
	}
	if msg.native != nil {
		// The provider compacted its own session; the transcript and resume
		// state stay as they are.
		return m.showFooterSuccess(fmt.Sprintf("Context compacted natively (%d → %d tokens).", msg.native.PreTokens, msg.native.PostTokens))
	}
	if msg.result == nil {
		return m.showFooterError("Compaction failed: no result returned.")
	}
	m.messagesMu.Lock()
	full := append([]session.Message(nil), m.messages...)
	m.messagesMu.Unlock()
	updated, activeStart, refreshed, nextPrompt, hasPrompt, err := m.applyCompactionWithPrompt(context.Background(), m.sess, full, msg.result)
	if err != nil {
		return m.showFooterError(fmt.Sprintf("Compaction finished, but saving failed: %v", err))
	}
	m.setStreamingContextMessages(msg.result.NewMessages)
	m.applyCompactionToUI(compactionAppliedMsg{
		sessionID:   sessionIDOf(m.sess),
		messages:    updated,
		activeStart: activeStart,
		refreshed:   refreshed,
		model:       msg.result.Model,
		usage:       msg.result.Usage,
		prompt:      nextPrompt,
		hasPrompt:   hasPrompt,
	})
	m.resetPendingAssistantAfterCompaction()

	if m.engine != nil {
		m.engine.ResetConversation()
		m.engine.SetContextEstimateBaseline(0, 0)
	}
	return m.showFooterSuccess("Conversation compacted.")
}
