package clibin

import (
	"slices"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// unsentMessages returns what a resumed session hasn't had yet, given what
// core.SentMessages said about the last request it had. contextSent is nil for
// state saved before 2026-12-23, when sent also counted request-only messages.
// It returns false when the session doesn't match the conversation and has to
// start over.
func unsentMessages(messages []core.Message, sent int, contextSent []string) ([]core.Message, bool) {
	saved, _ := core.SentMessages(messages)
	if contextSent == nil {
		// The session has had at least everything before its last reply.
		replied := 0
		for i, message := range slices.Backward(messages) {
			if message.Role == core.RoleAssistant {
				replied, _ = core.SentMessages(messages[:i+1])
				break
			}
		}
		if replied == 0 || sent > len(messages) {
			return nil, false
		}
		sent = min(sent, replied)
	}
	if sent > saved {
		return nil, false
	}
	return grokResumeMessages(core.Unsent(messages, sent, contextSent)), true
}
