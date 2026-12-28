// Package swarmcommand owns the one-off launch instruction and its placement in
// the private /swarm conversation.
package swarmcommand

import (
	"errors"
	"fmt"
	"slices"

	"github.com/term-llm/term-llm/internal/codemode"
	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
)

const swarmInstructionHeading = "/swarm — for the following user request only"

const swarmInstruction = swarmInstructionHeading + `
The reference above is the result of swarm.help(). Do not fetch it again.
You are the coordinator. Design the roster for the user's task and write a
spawn_script cell that calls swarm.run(). Do not loop over spawn_agent.

Unless the user says otherwise:
- Use 10 workers, excluding yourself, in one wave.
- Set the run's model explicitly to %q.
- Leave concurrency to the host.

Honor requested counts, model mixes, roles and stages. Count workers, not
inputs: “20 Neon workers” means 20 workers; “20 commits” does not.
Use known provider:model selectors. If a requested model is unclear or
unavailable, or a roster exceeds the limit, ask rather than substituting
models or silently reducing the count.

Inspect what you need, then briefly announce the roster and approach.
Give suitable agents self-contained assignments. Split work by scope or
perspective unless independent attempts are more useful. For edits, assign
disjoint ownership and integrate shared changes yourself.

Follow the receipt and recovery instructions above. Continue existing work
on tool results or steering; don't launch it again. Verify important findings,
test changes and give one answer, including failures and coverage gaps.`

// Turn belongs to one engine loop. Its zero value does nothing. Keep the
// instruction out of history, compaction, usage counts and restart snapshots.
type Turn struct {
	instruction string
	originalID  string
	trailing    int
	prompt      int
	projectedID string
	reported    bool
}

// Count backwards from the end: provider projection may remove metadata-only
// messages in earlier history. The only prompts after the human request are
// host reminders, which have provider-visible text as well as a local marker.
func invocation(messages []core.Message) (trailing int, id string) {
	for _, msg := range slices.Backward(messages) {
		if !core.IsPrompt(msg) {
			continue
		}
		if !core.IsGoalSteeringMessage(msg) && !core.HasPartType(msg.Parts, core.PartJobNotification) && !core.HasPartType(msg.Parts, core.PartSwarmMessage) {
			return trailing, core.PromptID(msg)
		}
		trailing++
	}
	return 0, ""
}

// Started distinguishes an uncommitted retry from a new admission.
func (t *Turn) Started() bool { return t.instruction != "" }

// Start captures the exact invocation before any summarizer can replace it.
func (t *Turn) Start(messages []core.Message, limit int, selector string) {
	_, t.originalID = invocation(messages)
	t.instruction = codemode.SwarmHelp(limit) + "\n\n" + fmt.Sprintf(swarmInstruction, selector)
}

var errMissingInvocation = errors.New("/swarm needs the original user request. Please resend the command. No workers started.")

// Report emits a display receipt once the provider has opened the request.
// Transport retries and subsequent tool turns reuse the same instruction.
func (t *Turn) Report(send corestream.Sender) {
	if t.projectedID != "" && !t.reported {
		t.reported = true
		_ = send.Send(core.Event{Type: core.EventSwarmInstructions})
	}
}

// Anchor accounts for compaction moving the invocation before launch, including
// a retry after context overflow. Never launch on a paraphrase of the task.
func (t *Turn) Anchor(messages []core.Message) error {
	trailing, id := invocation(messages)
	if id == "" || id != t.originalID {
		return errMissingInvocation
	}
	t.trailing = trailing
	t.prompt = 0
	return nil
}

// Project inserts the instruction only in the provider-facing copy. The saved
// prompt ordinal ignores request-only context. If compaction replaces the
// anchor, retire it rather than attaching it to a later steering message.
func (t *Turn) Project(req *core.Request) error {
	if !t.Started() {
		return nil
	}
	launch := req.SwarmModel != ""
	req.SwarmModel = ""
	if t.prompt == 0 {
		// Freeze the projected ordinal before any steering can append.
		for _, msg := range req.Messages {
			if core.IsPrompt(msg) {
				t.prompt++
			}
		}
		t.prompt -= t.trailing
	}
	n := 0
	for i, msg := range req.Messages {
		if !core.IsPrompt(msg) {
			continue
		}
		n++
		if n != t.prompt {
			continue
		}
		id := core.PromptID(msg)
		if t.projectedID != "" && t.projectedID != id {
			break
		}
		t.projectedID = id
		req.Messages = slices.Insert(slices.Clip(req.Messages), i, core.RequestOnlyText(core.RoleDeveloper, t.instruction))
		req.IncludeDeveloperInContinuation = true
		return nil
	}
	if launch {
		return errMissingInvocation
	}
	*t = Turn{}
	return nil
}
