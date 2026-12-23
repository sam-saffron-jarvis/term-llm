package chat

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	transcriptstore "github.com/term-llm/term-llm/internal/session/transcript"
)

// turnOpening holds every row written ahead of a user turn. It is planned
// without side effects, stored in one batch and only then shown, so a turn the
// store refuses leaves neither the transcript nor the model half-changed: a
// deferred model-switch marker and a pending skill activation stay pending.
type turnOpening struct {
	system      *session.Message   // shown ahead of the loaded history
	saveSystem  bool               // unless it was saved before a compaction
	context     []*session.Message // conversation start and platform context
	modelSwitch *session.Message
	skill       *session.Message
	user        *session.Message
	platform    bool // platform context records the session's current origin
}

func (o turnOpening) rows() []*session.Message {
	rows := make([]*session.Message, 0, 6)
	if o.saveSystem {
		rows = append(rows, o.system)
	}
	rows = append(rows, o.context...)
	for _, row := range []*session.Message{o.modelSwitch, o.skill, o.user} {
		if row != nil {
			rows = append(rows, row)
		}
	}
	return rows
}

// planTurnOpening collects the system prompt, conversation start and platform
// context a turn still needs, then the deferred marker, skill activation and
// user row, in transcript order.
func (m *Model) planTurnOpening(user *session.Message) turnOpening {
	opening := turnOpening{user: user}
	if instructions := m.config.Chat.Instructions; instructions != "" && !m.hasSystemMessage() {
		opening.system = session.NewMessage(m.sess.ID, core.SystemText(instructions), -1)
		// A copy saved after the summary of a compacted chat would be sent along
		// with the prompt that every request to it starts with.
		opening.saveSystem = !session.HasCompactionBoundary(m.sess)
	}
	existing := m.conversationMessages()
	if _, hasStart := llm.ConversationStartFrom(existing); !hasStart && !hasConversationTurn(existing) && m.currentAgent.TimeGroundingEnabled() {
		start := time.Now()
		row := session.NewMessage(m.sess.ID, llm.ConversationStartMessage(start), -1)
		row.CreatedAt = start
		opening.context = append(opening.context, row)
	}
	if m.shouldInjectPlatformDeveloperMessage() {
		platform := llm.PlatformContextMessage(strings.TrimSpace(m.platformDeveloperMessage))
		opening.context = append(opening.context, session.NewMessage(m.sess.ID, platform, -1))
		opening.platform = true
	}
	if m.pendingModelSwitch != nil {
		opening.modelSwitch = session.NewMessage(m.sess.ID, core.ModelSwapEventMessage(*m.pendingModelSwitch), -1)
	}
	if activation := m.pendingSkillActivation; activation != nil && activation.Skill != nil {
		opening.skill = skillActivationMessage(m.sess.ID, activation)
	}
	return opening
}

func (m *Model) hasSystemMessage() bool {
	for _, msg := range m.messages {
		if msg.Role == core.RoleSystem {
			return true
		}
	}
	return false
}

func hasConversationTurn(messages []core.Message) bool {
	for _, message := range messages {
		if message.Role == core.RoleUser || message.Role == core.RoleAssistant || message.Role == core.RoleTool {
			return true
		}
	}
	return false
}

// openTurn stores a turn's opening rows as the first fenced write of the
// claimed turn, then shows them and returns the work that follows a committed
// turn. summary names the session and its handover file on the first turn.
func (m *Model) openTurn(user *session.Message, summary string) ([]tea.Cmd, error) {
	opening := m.planTurnOpening(user)
	if m.store != nil {
		ctx := m.pendingTurnLease.Load().context(context.Background())
		if err := transcriptstore.AppendTurnInput(ctx, m.store, m.sess.ID, opening.rows()...); err != nil {
			return nil, err
		}
	}
	m.applyTurnOpening(opening, summary)

	cmds := []tea.Cmd{m.scheduleTitleFallbackCmd()}
	// Name the handover file from the first user message so it carries a
	// descriptive filename from the start.
	if m.userMessageCount() == 1 {
		cmds = append(cmds, m.maybeNameHandoverCmd(summary))
	}
	return cmds, nil
}

func (m *Model) applyTurnOpening(opening turnOpening, summary string) {
	if opening.system != nil {
		m.prependMessage(*opening.system)
	}
	for _, row := range opening.context {
		m.insertDeveloperMessage(*row)
	}
	metadataChanged := opening.platform
	if opening.platform {
		m.sess.Origin = m.currentOrigin
	}
	if opening.modelSwitch != nil {
		m.pendingModelSwitch = nil
		m.messagesMu.Lock()
		m.messages = append(m.messages, *opening.modelSwitch)
		m.messagesMu.Unlock()
		// Leaving the alt-screen stream cache in place would render the previous
		// assistant turn twice once a marker follows it.
		m.invalidateViewCache()
	}
	m.pendingSkillActivation = nil
	if opening.skill != nil {
		m.messages = append(m.messages, *opening.skill)
	}
	if m.store != nil {
		if opening.user.ID > 0 {
			// The active user is the first completed and durable boundary of this run.
			m.activeBranchAnchorID = opening.user.ID
		}
		m.sess.UserTurns++ // The store counted the turn with its row.
		if m.sess.Summary == "" {
			m.sess.Summary = session.TruncateSummary(summary)
			metadataChanged = true
		}
		if metadataChanged {
			_ = m.store.Update(context.Background(), m.sess)
		}
	}
	m.messages = append(m.messages, *opening.user)
	m.invalidateHistoryCache()
}

// refuseUnsavedUserTurn releases the claim of a turn whose opening rows could
// not be stored. The composer still holds the draft, so the user can retry.
func (m *Model) refuseUnsavedUserTurn(err error, cmds []tea.Cmd) (tea.Model, tea.Cmd) {
	m.releaseTurnLease(m.pendingTurnLease.Load(), session.ResponseRunCancelled)
	_, footer := m.showFooterError(fmt.Sprintf("Message not sent: could not save it to the session: %v", err))
	return m, tea.Batch(append(cmds, footer)...)
}
