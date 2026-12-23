package clibin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

// claudeStableMessages returns the durable transcript that resume boundaries are
// measured against. req.Messages also carries request-only context, such as the
// live script roster, that nobody saves. Counting it would make the next request
// look like a history rewrite and replay the whole transcript.
func claudeStableMessages(req core.Request) []core.Message {
	if req.ProviderConversation != nil {
		return req.ProviderConversation.Messages
	}
	return core.SavedMessages(req.Messages)
}

// resumeBoundaryValid reports whether Claude Code's resumed session still lines
// up with the transcript prefix term-llm recorded as delivered. State persisted
// before transcript fingerprinting has no digest; treat it as unverifiable
// rather than diverged so in-flight conversations keep resuming. A boundary from
// before 2026-12-23 that counted request-only context is updated.
func (p *ClaudeBinProvider) resumeBoundaryValid(req core.Request) bool {
	messages := claudeStableMessages(req)
	if p.messagesSent <= 0 {
		return true
	}
	if p.messagesSent <= len(messages) && (p.transcriptDigest == "" || claudeDigestMatches(messages, p.messagesSent, p.transcriptDigest)) {
		return true
	}
	if req.ProviderConversation == nil || req.ProviderConversation.Earlier == nil {
		return false
	}
	for _, prefix := range req.ProviderConversation.Earlier(p.messagesSent) {
		if claudeDigestMatches(prefix, len(prefix), p.transcriptDigest) {
			p.messagesSent, p.contextSent = core.SentMessages(prefix)
			p.transcriptDigest = claudeTranscriptDigest(messages, p.messagesSent)
			return true
		}
	}
	return false
}

// messagesForClaudeTurn returns what this turn must send: only messages the
// resumed session has not seen, plus the current request-only context.
func (p *ClaudeBinProvider) messagesForClaudeTurn(req core.Request) []core.Message {
	if req.Ephemeral || p.sessionID == "" || p.messagesSent <= 0 {
		return req.Messages
	}
	messages := core.Unsent(req.Messages, p.messagesSent, p.contextSent)
	if len(messages) == 0 {
		messages = core.LatestPrompt(req.Messages) // It failed, and is tried again.
	}
	if delivery := claudeResumeDelivery(messages); len(delivery) > 0 {
		messages = delivery
	}
	if req.ProviderConversation != nil {
		messages = core.WithTurnContext(messages, req.ProviderConversation.TurnContext)
	}
	return messages
}

func (p *ClaudeBinProvider) recordTurnBoundary(req core.Request, resumedSessionID string, err error) {
	// An API-error result still acknowledges the input and may follow committed
	// MCP tools. Save that boundary for explicit continuation, never replay the
	// stream automatically. Startup/transport errors do not acknowledge input.
	accepted := err == nil || (p.sessionID != "" && strings.HasPrefix(err.Error(), "claude API error:"))
	if !req.Ephemeral && err != nil && isPromptTooLong(err) {
		// The native session now holds a context the API rejects outright.
		// Resuming it can never succeed: every later turn, however short, re-sends
		// the same oversized context and fails again, and Claude Code cannot
		// natively compact a single oversized exchange. Drop it so the next turn
		// (or the engine's condensed retry, or a manual compaction) starts from
		// term-llm's durable transcript.
		// Trade-off: a healthy session that overflowed only because of one huge
		// new input is dropped too; the durable transcript loses nothing.
		runtimeoutput.Warn("claude-bin prompt too long; discarding native session so it is not resumed",
			"session_id", p.sessionID)
		p.ResetConversation()
		return
	}
	if !req.Ephemeral && !accepted {
		// A process/transport failure leaves it unknown how much input the native
		// session consumed. Neither a zero nor a prior turn's cursor is safe:
		// persisting either would replay input into an already-mutated session.
		// Discard only native state; durable tool results/history remain intact
		// and explicit continuation can fall back to a fresh conversation.
		p.ResetConversation()
		return
	}

	// Track messages sent so we don't re-send them on resume, and fingerprint
	// that prefix so a later history rewrite cannot be mistaken for a clean
	// continuation. Ephemeral requests are isolated and must not alter resume
	// accounting.
	if !req.Ephemeral && accepted {
		stable := claudeStableMessages(req)
		p.messagesSent, p.contextSent = core.SentMessages(req.Messages)
		p.transcriptDigest = claudeTranscriptDigest(stable, p.messagesSent)
		// A branch owns the session Claude Code reported back to it. Continuing
		// to pass --fork-session would branch again on every later turn, leaving
		// an orphan session per exchange and no accumulating session for a
		// promoted conversation to continue. Only stop forking once the CLI has
		// actually moved us onto a different session.
		if p.shouldForkSession(req) && p.sessionID != "" && p.sessionID != resumedSessionID {
			p.forkSession = false
		}
		if !p.forkSession {
			if owner := strings.TrimSpace(req.SessionID); owner != "" {
				p.owner = owner
			}
		}
	}
}

func (p *ClaudeBinProvider) shouldForkSession(req core.Request) bool {
	if p.forkSession {
		return true
	}
	reqOwner := strings.TrimSpace(req.SessionID)
	return p.owner != "" && reqOwner != "" && p.owner != reqOwner
}

type claudeBinProviderState struct {
	SessionID        string   `json:"session_id"`
	Owner            string   `json:"owner,omitempty"`
	ForkSession      bool     `json:"fork_session,omitempty"`
	InFlight         bool     `json:"in_flight,omitempty"`
	MessagesSent     int      `json:"messages_sent"`
	ContextSent      []string `json:"sent_context,omitempty"`
	TranscriptDigest string   `json:"transcript_digest,omitempty"`
	WorkingDir       string   `json:"working_dir,omitempty"`
	ContextModel     string   `json:"context_model,omitempty"`
	ContextWindow    int      `json:"context_window,omitempty"`
	ContextSelector  string   `json:"context_selector,omitempty"`
}

// ExportProviderState persists Claude Code's session id plus the term-llm
// transcript boundary already submitted to that session. On runtime rehydrate,
// ImportProviderState lets claude-bin continue with --resume instead of
// replaying the whole stored transcript as fresh stdin.
func (p *ClaudeBinProvider) ExportProviderState() ([]byte, bool) {
	if p.sessionID == "" {
		return nil, false
	}
	state := claudeBinProviderState{
		SessionID:        p.sessionID,
		Owner:            p.owner,
		ForkSession:      p.forkSession,
		InFlight:         p.activeStream.Load(),
		MessagesSent:     p.messagesSent,
		ContextSent:      p.contextSent,
		TranscriptDigest: p.transcriptDigest,
		WorkingDir:       p.sessionWorkingDir,
	}
	if p.contextReport.window > 0 && p.contextReport.selector != "" {
		state.ContextModel, state.ContextWindow = p.contextReport.model, p.contextReport.window
		state.ContextSelector = p.contextReport.selector
	}
	data, err := json.Marshal(state)
	if err != nil {
		return nil, false
	}
	return data, true
}

// ImportProviderState restores Claude Code resume state previously returned by
// ExportProviderState.
func (p *ClaudeBinProvider) ImportProviderState(data []byte) error {
	var state claudeBinProviderState
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("decode claude-bin provider state: %w", err)
	}
	state.SessionID = strings.TrimSpace(state.SessionID)
	if state.SessionID == "" {
		return fmt.Errorf("decode claude-bin provider state: missing session_id")
	}
	if state.MessagesSent < 0 {
		return fmt.Errorf("decode claude-bin provider state: negative messages_sent")
	}
	if state.ForkSession && state.InFlight {
		return fmt.Errorf("decode claude-bin provider state: parent session is in flight")
	}
	p.sessionID = state.SessionID
	p.owner = strings.TrimSpace(state.Owner)
	p.forkSession = state.ForkSession
	p.messagesSent, p.contextSent = state.MessagesSent, state.ContextSent
	// State written before transcript fingerprinting carries no digest. Treat it
	// as unverifiable rather than diverged so in-flight sessions keep resuming;
	// the next completed turn records a digest and verification resumes.
	p.transcriptDigest = state.TranscriptDigest
	// The cached prompt may belong to another session; use the caller's until
	// this session's next turn.
	p.sessionWorkingDir, p.lastSystemPrompt = state.WorkingDir, ""
	// The optional window is a hint until the next main assistant confirms its model.
	p.contextReport.restoreWindow(state.ContextModel, state.ContextWindow, state.ContextSelector)
	return nil
}

// claudeTranscriptDigest fingerprints the first n messages of a transcript so a
// resumed Claude Code session can be checked against the conversation term-llm
// believes it already delivered. Undo, branching and other history rewrites can
// replace earlier turns without shortening the transcript, and resuming on a
// stale boundary silently drops or duplicates conversation.
//
// System messages are excluded: they travel as --system-prompt on every turn,
// not in Claude's session, and a changed agent prompt is not a history rewrite.
// Including them made every long session replay its whole transcript as one
// message after a prompt change plus restart.
func claudeTranscriptDigest(messages []core.Message, n int) string {
	return claudeDigest(messages, n, false)
}

// claudeDigestMatches accepts the current digest and the legacy one, which
// included system messages, so previously persisted state keeps resuming.
func claudeDigestMatches(messages []core.Message, n int, digest string) bool {
	return digest != "" && (digest == claudeDigest(messages, n, false) || digest == claudeDigest(messages, n, true))
}

func claudeDigest(messages []core.Message, n int, includeSystem bool) string {
	if n <= 0 || n > len(messages) {
		return ""
	}
	h := sha256.New()
	for _, msg := range messages[:n] {
		if msg.Role == core.RoleSystem && !includeSystem {
			continue
		}
		fmt.Fprintf(h, "\x00%s", msg.Role)
		for _, part := range msg.Parts {
			encoded, err := json.Marshal(part)
			if err != nil {
				// Message parts are expected to contain JSON-compatible transcript
				// data. Preserve a stable minimum fingerprint if that changes.
				fmt.Fprintf(h, "\x01%s\x02%s", part.Type, part.Text)
				continue
			}
			h.Write([]byte{1})
			h.Write(encoded)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}
