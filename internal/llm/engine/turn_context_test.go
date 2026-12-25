package engine

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// turnContextFixture prepares the requests of one growing conversation.
type turnContextFixture struct {
	*Engine
	t       *testing.T
	ctx     context.Context
	history []core.Message
	last    core.Request
	gate    chan struct{}
}

func newTurnContextFixture(t *testing.T) *turnContextFixture {
	f := &turnContextFixture{Engine: newFastSettleCodeEngine(), t: t, ctx: asyncCodeContext("cached", "spawn"), gate: make(chan struct{})}
	t.Cleanup(f.CloseCodeMode)
	must.NoErr(t, f.RegisterTool(codeTestTool{name: "gate", run: func(ctx context.Context, _ json.RawMessage) (core.ToolOutput, error) {
		select {
		case <-f.gate:
			return core.TextOutput("open"), nil
		case <-ctx.Done():
			return core.ToolOutput{}, ctx.Err()
		}
	}}))
	return f
}

func (f *turnContextFixture) spawn(code string) core.CodeModeCallResult {
	f.t.Helper()
	cell, err := f.ExecCodeMode(f.ctx, code, 0, 0)
	if err != nil || cell.IsError {
		f.t.Fatalf("spawn: %+v, %v", cell, err)
	}
	return cell
}

func (f *turnContextFixture) request(messages []core.Message) core.Request {
	return f.prepareProviderRequest(core.Request{SessionID: "cached", Messages: messages})
}

// send appends messages and prepares the next request. It may only add to the
// previous one: providers process everything after a changed message again.
func (f *turnContextFixture) send(step string, added ...core.Message) core.Request {
	f.t.Helper()
	f.history = append(f.history, added...)
	next := f.request(f.history)
	if n := len(f.last.Messages); n > len(next.Messages) || n > 0 && !reflect.DeepEqual(f.last.Messages, next.Messages[:n]) {
		f.t.Fatalf("%s: changed messages that were already sent:\n before %q\n after  %q", step, messageTexts(f.last), messageTexts(next))
	}
	if !reflect.DeepEqual(next.ProviderConversation.Messages, f.history) {
		f.t.Fatalf("%s: context leaked into the durable transcript: %q", step, messageTexts(next))
	}
	f.last = next
	return next
}

func messageTexts(req core.Request) []string {
	texts := make([]string, len(req.Messages))
	for i, message := range req.Messages {
		texts[i] = string(message.Role) + ": " + core.MessageText(message)
	}
	return texts
}

// rosters returns every script list in req, oldest first.
func rosters(req core.Request) []string {
	var out []string
	for _, message := range req.Messages {
		if text := core.MessageText(message); strings.Contains(text, "<live_code_cells>") {
			out = append(out, text)
		}
	}
	return out
}

func toolRound(id string) []core.Message {
	return []core.Message{
		buildAssistantMessage("", []core.ToolCall{{ID: id, Name: "gate"}}, ""),
		{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: id, Name: "gate", Content: id}}}},
	}
}

func TestScriptChangesKeepSentMessages(t *testing.T) {
	f := newTurnContextFixture(t)
	f.send("before any script", core.SystemText("policy"), core.UserText("first"))
	cell := f.spawn(`await tools.gate({})`)
	if got := rosters(f.send("script started", toolRound("one")...)); len(got) != 0 {
		t.Fatalf("the running turn already has the script's receipt: %q", got)
	}

	got := rosters(f.send("next turn", core.AssistantText("working"), core.UserText("second")))
	if len(got) != 1 || !strings.Contains(got[0], cell.CellID+" ") || !strings.Contains(got[0], "live=true") {
		t.Fatalf("next turn's scripts = %q, want %s live", got, cell.CellID)
	}
	if n := len(f.last.Messages); core.MessageText(f.last.Messages[n-2]) != got[0] || core.MessageText(f.last.Messages[n-1]) != "second" {
		t.Fatalf("scripts are not directly before the new user message: %q", messageTexts(f.last))
	}

	close(f.gate)
	awaitCodeModeTerminal(t, f.Engine, f.ctx, cell)
	waitCodeModeSlotIdle(t, f.Engine)
	f.send("script finished", toolRound("two")...)
	got = rosters(f.send("steering", core.UserText("third")))
	if len(got) != 2 || !strings.Contains(got[1], cell.CellID+" completed live=false") {
		t.Fatalf("scripts after steering = %q, want %s completed last", got, cell.CellID)
	}
	if got := rosters(f.send("nothing new", core.AssistantText("done"), core.UserText("fourth"))); len(got) != 2 {
		t.Fatalf("repeated unchanged scripts: %q", got)
	}

	f.CancelCodeModeCells() // also forgets finished scripts
	got = rosters(f.send("scripts forgotten", core.AssistantText("ok"), core.UserText("fifth")))
	if len(got) != 3 || strings.Contains(got[2], cell.CellID) || !strings.Contains(got[2], "none") {
		t.Fatalf("scripts after they were forgotten = %q, want none last", got)
	}
	if got := rosters(f.send("still none", core.AssistantText("ok"), core.UserText("sixth"))); len(got) != 3 {
		t.Fatalf("repeated that there are no scripts: %q", got)
	}
}

// Receipts leave with the messages that held them, so whatever is live must be
// listed again.
func TestShortenedTranscriptListsScriptsAgain(t *testing.T) {
	prompt := core.UserText("keep working")
	for _, tc := range []struct {
		name  string
		after []core.Message
	}{
		{"compacted", []core.Message{core.SystemText("policy"), core.UserText("summary"), core.UserText("keep working")}},
		{"same prompt retained", []core.Message{core.SystemText("policy"), prompt}},
		{"different prompt", append([]core.Message{core.SystemText("policy"), core.UserText("try again"), core.AssistantText("ok")}, toolRound("other")...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTurnContextFixture(t)
			f.send("first", core.SystemText("policy"), prompt)
			cell := f.spawn(`await tools.gate({})`)
			f.send("script started", toolRound("one")...)
			req := f.request(tc.after)
			if got := rosters(req); len(got) != 1 || !strings.Contains(got[0], cell.CellID) {
				t.Fatalf("scripts = %q, want %s", got, cell.CellID)
			}
			f.history, f.last = tc.after, req
			f.send("resumed", toolRound("two")...)
		})
	}
}

// Requests that aren't the conversation's next turn must not decide what it
// has been told.
func TestSideRequestsKeepSentMessages(t *testing.T) {
	f := newTurnContextFixture(t)
	f.send("first", core.SystemText("policy"), core.UserText("first"))
	cell := f.spawn(`await tools.gate({})`)
	f.send("second", core.AssistantText("ok"), core.UserText("second"))
	f.CancelCodeMode(f.ctx, cell.CellID)
	waitCodeModeSlotIdle(t, f.Engine)

	brief := f.prepareRecallBrief(core.Request{SessionID: "cached", Messages: append(append([]core.Message(nil), f.history...), core.UserText(CompactionPrompt))}, false)
	assertRecallPrefix(t, f.last, brief)
	if n := len(brief.Messages); n != len(f.last.Messages)+1 {
		t.Fatalf("brief added context of its own: %q", messageTexts(brief))
	}
	f.prepareProviderRequest(core.Request{SessionID: "cached", Ephemeral: true, Messages: []core.Message{core.UserText("title this")}})
	f.send("after side requests", toolRound("one")...)
}

func TestRecallCueKeepsSentMessages(t *testing.T) {
	b := &recallTestBinding{id: "chat", current: true}
	p := &fakeProvider{script: func(call int, _ core.Request) []core.Event {
		if call == 0 {
			return []core.Event{{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "read", Name: core.SessionReadToolName}}}
		}
		return []core.Event{{Type: core.EventTextDelta, Text: "answer"}}
	}}
	registry := registerRecallTestTools(t, nil)
	e := NewEngine(p, registry)
	var history []core.Message
	e.SetTurnCompletedCallback(func(_ context.Context, _ int, messages []core.Message, _ core.TurnMetrics) error {
		history = append(history, messages...)
		return nil
	})
	for _, prompt := range []string{"first", "second"} {
		history = append(history, core.UserText(prompt))
		runRecallTest(t, e, b.context(t), core.Request{
			SessionID: b.id, Tools: registry.AllSpecs(), Messages: append([]core.Message(nil), history...), MaxTurns: 2,
			// Neither an answer-only turn nor the debug preview, which has no
			// cue, may change what the conversation was told.
			LastTurnToolChoice: &core.ToolChoice{Mode: core.ToolChoiceNone}, DebugRaw: true,
		})
	}
	if len(p.calls) != 3 {
		t.Fatalf("provider calls = %d, want 3", len(p.calls))
	}
	for i, sent := range p.calls {
		if got := recallCueCount(sent.Messages); got != 1 || recallCueCount(sent.Messages[:1]) != 1 {
			t.Errorf("request %d: %d cues, want only the one before the first message: %q", i, got, messageTexts(sent))
		}
	}
}
