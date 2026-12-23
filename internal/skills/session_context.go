package skills

import (
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// SessionContext sends the instructions of active skills that the transcript
// doesn't have: skills loaded by mentioning them in a message, and ones whose
// activation result was shortened. They go before the latest user message and
// stay there afterwards, because providers process everything after a changed
// message again. A compaction ends that: afterwards only what the latest user
// message mentions is sent again. The zero value is ready to use.
type SessionContext struct {
	records  func() core.SessionRecords
	mu       sync.Mutex
	sessions map[string]*activeSkills
}

type activeSkills struct {
	instructions map[string]string // by skill, for skills activated in this process
	compaction   string            // core.PromptID of the summary they were activated after
	sent         []sentInstructions
}

type sentInstructions struct {
	Text     string `json:"text"`
	UserTurn int    `json:"user_turn"` // number of the user message they precede
	Prompt   string `json:"prompt"`    // core.PromptID of that message
}

const sessionContextRecord = "skill-context.v1"

// SetRecords lets sent instructions survive a restart.
func (c *SessionContext) SetRecords(records func() core.SessionRecords) { c.records = records }

// Activated notes the instructions of a skill that is ready to use.
func (c *SessionContext) Activated(sessionID, skill, instructions string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sessionLocked(sessionID).instructions[skill] = instructions
}

func (c *SessionContext) active(sessionID, skill string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.sessionLocked(sessionID).instructions[skill]
	return ok
}

// Reset forgets a session after its transcript changed. Instructions sent
// before a message it still has return from its record.
func (c *SessionContext) Reset(sessionID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.sessions, sessionID)
}

// compacted forgets the instructions of all other skills if they were activated
// before the latest compaction.
func (c *SessionContext) compacted(sessionID, compaction string, mentioned []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	session := c.sessionLocked(sessionID)
	if session.compaction != compaction {
		session.compaction = compaction
		maps.DeleteFunc(session.instructions, func(skill, _ string) bool { return !slices.Contains(mentioned, skill) })
	}
}

func (c *SessionContext) sessionLocked(sessionID string) *activeSkills {
	session := c.sessions[sessionID]
	if session == nil {
		session = &activeSkills{instructions: make(map[string]string)}
		if c.records != nil {
			c.records().Load(sessionID, sessionContextRecord, &session.sent)
		}
		if c.sessions == nil {
			c.sessions = make(map[string]*activeSkills)
		}
		c.sessions[sessionID] = session
	}
	return session
}

// Insert returns messages with those instructions, after calling load for
// skills that request mentions and aren't active yet. request is what the user
// said last, and compaction the core.PromptID of the latest compaction summary.
// Either can be empty.
func (c *SessionContext) Insert(sessionID string, messages []core.Message, request, compaction string, load func(skill string) (string, error)) []core.Message {
	if strings.TrimSpace(sessionID) == "" && compaction == "" {
		c.Reset(sessionID) // A one-shot run starts.
	}
	var prompts []string
	var transcript strings.Builder
	for _, message := range messages {
		if core.IsPrompt(message) {
			prompts = append(prompts, core.PromptID(message))
		}
		transcript.WriteString(core.MessageText(message))
		transcript.WriteString(core.CollectToolResultText(message.Parts))
		transcript.WriteByte('\n')
	}
	names := inlineReferences(request)
	c.compacted(sessionID, compaction, names)
	for _, skill := range names {
		if !c.active(sessionID, skill) {
			if instructions, err := load(skill); err == nil {
				c.Activated(sessionID, skill, instructions)
			}
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	session := c.sessionLocked(sessionID)
	recorded := len(session.sent)
	session.sent = slices.DeleteFunc(session.sent, func(s sentInstructions) bool {
		return s.UserTurn < 1 || s.UserTurn > len(prompts) || s.Prompt != prompts[s.UserTurn-1]
	})
	changed := len(session.sent) != recorded
	for _, skill := range slices.Sorted(maps.Keys(session.instructions)) {
		text := session.instructions[skill]
		if len(prompts) == 0 || strings.Contains(transcript.String(), text) ||
			slices.ContainsFunc(session.sent, func(s sentInstructions) bool { return s.Text == text }) {
			continue
		}
		session.sent = append(session.sent, sentInstructions{text, len(prompts), prompts[len(prompts)-1]})
		changed = true
	}
	if changed && c.records != nil {
		c.records().Save(sessionID, sessionContextRecord, session.sent)
	}
	for _, s := range session.sent {
		kept := slices.ContainsFunc(messages, func(message core.Message) bool {
			return message.Role == core.RoleDeveloper && strings.Contains(core.MessageText(message), s.Text)
		})
		if !kept {
			messages = core.InsertRequestContext(messages, s.Text, s.UserTurn)
		}
	}
	return messages
}
