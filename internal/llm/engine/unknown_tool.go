package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
)

// InvalidToolArgsLoopError re-exports the typed loop-guard error for engine callers.
type InvalidToolArgsLoopError = core.InvalidToolArgsLoopError

// IsInvalidToolArgsLoopError reports whether err indicates the engine stopped
// due to repeated invalid tool-call arguments.
func IsInvalidToolArgsLoopError(err error) bool { return core.IsInvalidToolArgsLoopError(err) }

// A provider can mix server calls, client passthrough and invented names in
// one response. Only engine-owned calls belong in the follow-up transcript.
type asyncToolBatch struct {
	local         []core.ToolCall
	unknown       map[int]bool // indexes in local
	invalidCount  int          // count of local calls with InvalidArguments != nil
	clientHandoff bool
}

func (e *Engine) splitAsyncTools(ctx context.Context, req *core.Request, calls []core.ToolCall) asyncToolBatch {
	var batch asyncToolBatch
	for _, call := range calls {
		if call.InvalidArguments != nil {
			batch.invalidCount++
			batch.local = append(batch.local, call)
			continue
		}
		name, mapped := req.ToolMap[call.Name]
		if !mapped {
			name = call.Name
		}
		_, clock := persistentClockForCall(ctx, name)
		if _, registered := e.tools.Get(name); !registered && !clock {
			// The client-facing name is the declaration, even if the server
			// target of an explicit mapping isn't currently installed.
			if mapped || hasToolNamed(req.Tools, call.Name) {
				env.debugToolCall(req.Debug, call) // already forwarded during streaming
				continue
			}
			if batch.unknown == nil {
				batch.unknown = make(map[int]bool)
			}
			batch.unknown[len(batch.local)] = true
		}
		batch.local = append(batch.local, call)
	}
	// With no registered calls, a genuine client call still ends the run.
	// An invented or malformed sibling gets an error, not a turn ahead of the client.
	batch.clientHandoff = len(batch.local) < len(calls) && len(batch.local) == len(batch.unknown)+batch.invalidCount
	return batch
}

// Answer unknown names and malformed JSON calls without dispatching them. A
// previous call in the batch could register a new tool, and inline-only
// adapters (e.g. suggest_commands) must not turn an undeclared call into a
// success. On suspension, leave real tools unannounced and under their
// original names for resumePending.
func (e *Engine) prepareAsyncTools(c *engineTurnCompletion, batch asyncToolBatch, suspend bool) (registered []core.ToolCall, failures []core.Message, err error) {
	for i, call := range batch.local {
		unknown, invalid := batch.unknown[i], call.InvalidArguments != nil
		if !unknown && !invalid {
			if mapped, ok := c.req.ToolMap[call.Name]; ok && !suspend {
				call.Name = mapped
			}
			registered = append(registered, call)
			if suspend {
				continue
			}
		}
		env.debugToolCall(c.req.Debug, call)
		info := e.getToolPreview(call)
		if err := c.send.Send(core.Event{Type: core.EventToolExecStart, ToolCallID: call.ID, ToolName: call.Name, ToolInfo: info, ToolArgs: call.Arguments}); err != nil {
			return nil, nil, err
		}
		if invalid || unknown {
			msg := core.ToolErrorMessage(call.ID, call.Name, fmt.Sprintf("Error: tool not registered: %s", call.Name), call.ThoughtSig)
			if invalid {
				msg = core.InvalidToolArgsErrorMessage(call, c.terminationReason)
			}
			text := msg.Parts[0].ToolResult.Content
			env.debugToolResult(c.req.Debug, call.ID, call.Name, text)
			sendToolExecEndFor(c.ctx, c.send, core.Event{
				Type: core.EventToolExecEnd, ToolCallID: call.ID, ToolName: call.Name, ToolInfo: info,
				ToolSuccess: false, ToolOutput: scriptToolErrorOutput(c.ctx, call.Name, text),
			})
			failures = append(failures, msg)
		}
	}
	return registered, failures, nil
}

// executeToolCalls preserves dispatch order, including for parallel batches.
// Insert synthetic errors at the original positions in the model's batch.
func (b asyncToolBatch) results(executed, failures []core.Message) []core.Message {
	if len(failures) == 0 {
		return executed
	}
	if len(executed) == 0 {
		return failures
	}
	results := make([]core.Message, len(b.local))
	for i := range results {
		if b.unknown[i] || b.local[i].InvalidArguments != nil {
			results[i], failures = failures[0], failures[1:]
		} else {
			results[i], executed = executed[0], executed[1:]
		}
	}
	return results
}

func (e *Engine) resetInvalidToolArgsLoop(counter *int) {
	if counter != nil {
		*counter = 0
	}
}

func (e *Engine) trackInvalidToolArgsLoop(c *engineTurnCompletion, batch asyncToolBatch) error {
	if c.consecutiveInvalidToolArgTurns == nil {
		return nil
	}
	if len(batch.local) == 0 || batch.invalidCount != len(batch.local) || batch.clientHandoff {
		*c.consecutiveInvalidToolArgTurns = 0
		return nil
	}
	*c.consecutiveInvalidToolArgTurns++
	if *c.consecutiveInvalidToolArgTurns < core.MaxConsecutiveInvalidToolArgTurns {
		return nil
	}
	e.markSteeringRunNonConsuming()
	loopErr := core.NewInvalidToolArgsLoopError(*c.consecutiveInvalidToolArgTurns, batch.local[len(batch.local)-1])
	if err := c.send.Send(core.Event{Type: core.EventPhase, Text: core.WarningPhasePrefix + loopErr.Error() + "."}); err != nil {
		return err
	}
	return loopErr
}

func (e *Engine) rejectInvalidToolCallOutcome(ctx context.Context, call core.ToolCall, send corestream.Sender, debug bool) toolCallOutcome {
	text := core.FormatInvalidToolArgumentsError(call.Name, call.InvalidArguments, "")
	env.debugToolResult(debug, call.ID, call.Name, text)
	sendToolExecEndFor(ctx, send, core.Event{
		Type: core.EventToolExecEnd, ParentToolCallID: nestedParent(ctx), ToolCallID: call.ID,
		ToolName: call.Name, ToolInfo: e.getToolPreview(call), ToolSuccess: false,
		ToolOutput: scriptToolErrorOutput(ctx, call.Name, text),
	})
	return toolCallOutcome{call: call, err: errors.New(strings.TrimPrefix(text, "Error: "))}
}
