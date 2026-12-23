package core

import (
	"cmp"
	"slices"
	"sync"
)

// TurnContext is request-only context: what the model should know when a user
// message arrives, but the durable transcript must not store. Empty parts don't
// apply.
type TurnContext struct {
	Discovery    string `json:"discovery,omitempty"`     // the MCP servers tool_search can load tools from
	Scripts      string `json:"scripts,omitempty"`       // CodeModeRoster of the session's scripts
	Recall       string `json:"recall,omitempty"`        // how to search earlier messages
	Images       string `json:"images,omitempty"`        // how a text-only model can look at the images
	Terminal     string `json:"terminal,omitempty"`      // how to use the terminal shared with the user
	Plan         string `json:"plan,omitempty"`          // the active plan, unless the transcript has it
	PlanGuidance string `json:"plan_guidance,omitempty"` // when to use update_plan
}

// withdrawn replaces what the model was told before and no longer applies. An
// old plan needs no notice: only the model changes it.
var withdrawn = TurnContext{
	Discovery:    "tool_search is no longer available. Ignore earlier lists of the MCP servers it covered.",
	Scripts:      emptyCodeModeRoster,
	Terminal:     "The shared terminal is closed. Ignore the earlier <collaborative_shell> instructions: the shell tool runs commands in the session's working directory again and accepts all of its arguments.",
	PlanGuidance: "Ignore the earlier <update_plan_guidance>. It no longer applies.",
}

// parts lists the fields in the order the model gets them.
func (c *TurnContext) parts() []*string {
	return []*string{&c.Discovery, &c.Scripts, &c.Recall, &c.Images, &c.Terminal, &c.Plan, &c.PlanGuidance}
}

// Messages returns the context as developer messages.
func (c TurnContext) Messages() []Message {
	var out []Message
	for _, text := range c.parts() {
		if *text != "" {
			out = append(out, RequestOnlyText(RoleDeveloper, *text))
		}
	}
	return out
}

// Repeated returns the part of the context that ProviderConversation repeats.
func (c TurnContext) Repeated() []Message {
	return TurnContext{Discovery: c.Discovery, Scripts: c.Scripts, Recall: c.Recall}.Messages()
}

func (c TurnContext) updated(news TurnContext) TurnContext {
	parts := c.parts()
	for i, text := range news.parts() {
		*parts[i] = cmp.Or(*text, *parts[i])
	}
	return c
}

// SentTurnContext keeps each session's turn context where it was first sent.
// Providers cache requests by prefix: moving or updating it would make them
// process everything after it again, at cache-write prices, and makes newer
// Claude models drop their later thinking. News is therefore added at the end:
// after the latest tool result or before the next user message, whichever
// comes first. Scripts always wait for the message: until then, script results
// tell the model what changed. The zero value is ready to use.
type SentTurnContext struct {
	Records SessionRecords // lets the session's next engine repeat it too

	mu       sync.Mutex
	sessions map[string]turnContextLog
}

const turnContextRecord = "turn-context.v1"

// Insert returns messages with the context sent earlier, plus whatever in
// current the model hasn't been told. A preview leaves no trace: it doesn't
// count as sent.
func (s *SentTurnContext) Insert(sessionID string, messages []Message, current TurnContext, preview bool) []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	var prompts []string
	for _, message := range messages {
		if IsPrompt(message) {
			prompts = append(prompts, PromptID(message))
		}
	}
	known := s.sessions[sessionID]
	if seen := known.seen(prompts); seen < len(prompts) {
		// Another engine may have sent more: before a restart, or in between.
		var saved turnContextLog
		if s.Records.Load(sessionID, turnContextRecord, &saved) && saved.seen(prompts) > seen {
			known = saved
		}
	}
	log := known.next(messages, prompts, current, preview)
	if !preview {
		if s.sessions == nil {
			s.sessions = make(map[string]turnContextLog)
		}
		s.sessions[sessionID] = log
		if !log.equal(known) {
			s.Records.Save(sessionID, turnContextRecord, log)
		}
	}
	if len(log) == 0 {
		// Without a user message there is nothing to keep the context next to.
		return WithTurnContext(messages, current.Messages())
	}
	return log.insert(messages)
}

// Reset forgets what every session was sent, except for their records.
func (s *SentTurnContext) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions = nil
}

// turnContextLog is what one session was sent, by user message.
type turnContextLog []sentTurn

type sentTurn struct {
	Prompt  string        `json:"prompt"`           // PromptID of the user message
	Context TurnContext   `json:"context,omitzero"` // sent before it
	Late    []lateContext `json:"late,omitempty"`   // sent during the turn
}

// lateContext is news sent after a tool result.
type lateContext struct {
	ToolCallID string      `json:"tool_call_id"`
	Context    TurnContext `json:"context"`
}

// seen returns how many of the prompts l has turns for.
func (l turnContextLog) seen(prompts []string) int {
	n := 0
	for n < min(len(l), len(prompts)) && l[n].Prompt == prompts[n] {
		n++
	}
	return n
}

func (l turnContextLog) equal(other turnContextLog) bool {
	return slices.EqualFunc(l, other, func(a, b sentTurn) bool {
		return a.Prompt == b.Prompt && a.Context == b.Context && slices.Equal(a.Late, b.Late)
	})
}

// told returns what the model was told last.
func (l turnContextLog) told() TurnContext {
	var told TurnContext
	for _, turn := range l {
		told = told.updated(turn.Context)
		for _, late := range turn.Late {
			told = told.updated(late.Context)
		}
	}
	return told
}

func (l turnContextLog) next(messages []Message, prompts []string, current TurnContext, preview bool) turnContextLog {
	if told := l.told(); told.Recall != "" && told.Recall != current.Recall {
		l = nil // Never leave a hint about tools that were withdrawn.
	}
	results := make(map[string]bool)
	latestResult := "" // the tool call answered since the latest prompt or reply
	saved := SavedMessages(messages)
	for _, message := range saved {
		switch message.Role {
		case RoleUser, RoleAssistant:
			latestResult = ""
		case RoleTool:
			for _, part := range message.Parts {
				if part.ToolResult != nil && part.ToolResult.ID != "" {
					latestResult = part.ToolResult.ID
					results[latestResult] = true
				}
			}
		}
	}
	seen := l.seen(prompts)
	if !preview && seen > 0 && seen == len(prompts) && saved[len(saved)-1].Role == RoleUser {
		seen-- // The turn starts over: the script results it had are gone.
	}
	out := slices.Clone(l[:seen])
	for i, turn := range out {
		out[i].Late = slices.DeleteFunc(slices.Clone(turn.Late), func(late lateContext) bool { return !results[late.ToolCallID] })
	}
	news := current.since(out.told())
	for _, prompt := range prompts[seen:] {
		out = append(out, sentTurn{Prompt: prompt})
	}
	if seen < len(prompts) {
		// Not before earlier prompts without a turn: they were sent without this.
		out[len(out)-1].Context = news
	} else if news.Scripts = ""; seen > 0 && latestResult != "" && news != (TurnContext{}) {
		out[seen-1].Late = append(out[seen-1].Late, lateContext{latestResult, news})
	}
	return out
}

// since returns the parts of c that a model told something else must know.
func (c TurnContext) since(told TurnContext) TurnContext {
	before, replacement := told.parts(), withdrawn.parts()
	for i, text := range c.parts() {
		if *text == "" && *before[i] != "" {
			*text = *replacement[i]
		}
		if *text == *before[i] {
			*text = ""
		}
	}
	return c
}

func (l turnContextLog) insert(messages []Message) []Message {
	out := make([]Message, 0, len(messages)+2)
	turn := -1
	for _, message := range messages {
		if IsPrompt(message) {
			turn++
			out = append(out, l[turn].Context.Messages()...)
		}
		out = append(out, message)
		if message.Role != RoleTool || turn < 0 {
			continue
		}
		for _, late := range l[turn].Late {
			if slices.ContainsFunc(message.Parts, func(p Part) bool { return p.ToolResult != nil && p.ToolResult.ID == late.ToolCallID }) {
				out = append(out, late.Context.Messages()...)
			}
		}
	}
	return out
}
