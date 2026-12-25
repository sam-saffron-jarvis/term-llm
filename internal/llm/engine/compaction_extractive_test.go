package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func condenseToolTurn(i, resultChars int) []core.Message {
	id := fmt.Sprintf("call-%d", i)
	return []core.Message{
		{Role: core.RoleAssistant, Parts: []core.Part{
			{Type: core.PartText, Text: fmt.Sprintf("assistant note %d.", i)},
			{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: id, Name: "read_file", Arguments: []byte(fmt.Sprintf(`{"path":"file%d.go"}`, i))}},
		}},
		core.ToolResultMessage(id, "read_file", strings.Repeat("r", resultChars), nil),
	}
}

// condenseHistoryFixture is one conversation of user turns, each followed by
// tool calls with large results, ending with a new user message.
func condenseHistoryFixture(turns, toolsPerTurn, resultChars int) []core.Message {
	messages := []core.Message{core.SystemText("system prompt")}
	call := 0
	for turn := range turns {
		messages = append(messages, core.UserText(fmt.Sprintf("user request %d.", turn)))
		for range toolsPerTurn {
			messages = append(messages, condenseToolTurn(call, resultChars)...)
			call++
		}
	}
	return append(messages, core.UserText("latest request"))
}

func allMessageText(messages []core.Message) string {
	var b strings.Builder
	for _, message := range messages {
		b.WriteString(core.MessageText(message) + "\n")
	}
	return b.String()
}

// assertToolPairs fails when a retained tool result has lost its call.
func assertToolPairs(t *testing.T, messages []core.Message) {
	t.Helper()
	calls := map[string]bool{}
	for _, message := range messages {
		for _, part := range message.Parts {
			if part.ToolCall != nil {
				calls[part.ToolCall.ID] = true
			}
			if part.ToolResult != nil && !calls[part.ToolResult.ID] {
				t.Errorf("tool result %s has no call", part.ToolResult.ID)
			}
		}
	}
}

func TestCondenseHistoryFitsBudgetAndKeepsConversation(t *testing.T) {
	messages := condenseHistoryFixture(10, 5, 20_000)
	for _, budget := range []int{200_000, 100_000, 50_000} {
		result := env.CondenseHistory(messages, budget)
		if result == nil {
			t.Fatalf("budget %d: nothing condensed", budget)
		}
		if size := core.EstimateReplayTokens(result.NewMessages); size > budget {
			t.Errorf("budget %d: condensed to %d tokens", budget, size)
		} else if info := result.Info; info == nil || info.Kind != core.CompactionCondensed || info.AfterTokens != size || info.BeforeTokens != core.EstimateReplayTokens(messages) {
			t.Errorf("budget %d: facts = %+v", budget, info)
		}
		text := allMessageText(result.NewMessages)
		for turn := range 10 {
			if want := fmt.Sprintf("user request %d.", turn); strings.Count(text, want) != 1 {
				t.Errorf("budget %d: %q appears %d times, want once", budget, want, strings.Count(text, want))
			}
		}
		for call := range 50 {
			if want := fmt.Sprintf("assistant note %d.", call); strings.Count(text, want) != 1 {
				t.Errorf("budget %d: %q appears %d times, want once", budget, want, strings.Count(text, want))
			}
		}
		if first, last := result.NewMessages[0], result.NewMessages[len(result.NewMessages)-1]; core.MessageText(first) != "system prompt" || core.MessageText(last) != "latest request" {
			t.Errorf("budget %d: first/last = %q/%q", budget, core.MessageText(first), core.MessageText(last))
		}
		assertToolPairs(t, result.NewMessages)
		var full, short int
		for _, message := range result.NewMessages {
			switch n := len(core.CollectToolResultText(message.Parts)); {
			case n >= 20_000:
				full++
				if short == 0 && budget > 50_000 {
					t.Errorf("budget %d: a whole result precedes the shortened ones", budget)
				}
			case n > 0:
				short++
			}
		}
		if full == 0 || short == 0 {
			t.Errorf("budget %d: kept %d whole and %d shortened results, want both", budget, full, short)
		}
	}
}

// One long tool-using turn can exceed the budget by itself. Its request must
// survive even though it is older than everything else that is kept.
func TestCondenseHistoryKeepsRequestOfOversizedTurn(t *testing.T) {
	messages := condenseHistoryFixture(1, 400, 5_000)
	messages = messages[:len(messages)-1]
	const budget = 60_000
	result := env.CondenseHistory(messages, budget)
	if result == nil {
		t.Fatal("nothing condensed")
	}
	if size := core.EstimateReplayTokens(result.NewMessages); size > budget {
		t.Errorf("condensed to %d tokens, budget %d", size, budget)
	}
	assertToolPairs(t, result.NewMessages)
	index := slices.IndexFunc(result.NewMessages, func(m core.Message) bool { return core.MessageText(m) == "user request 0." })
	if index < 0 || index+1 >= len(result.NewMessages) || result.NewMessages[index+1].Role != core.RoleAssistant {
		t.Fatalf("request at %d of %d is not followed by recent work", index, len(result.NewMessages))
	}
}

// Claude Code runs its whole tool loop in one turn, saved as one assistant
// message that owns every call. Cutting inside that batch must keep the results
// that fit, with their calls, instead of dropping the batch.
func TestCondenseHistorySplitsToolBatch(t *testing.T) {
	batch := core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartText, Text: "batch note"}}}
	var results []core.Message
	for i := range 60 {
		turn := condenseToolTurn(i, 20_000)
		batch.Parts = append(batch.Parts, turn[0].Parts[1])
		results = append(results, turn[1])
	}
	messages := append([]core.Message{core.UserText("batch request"), batch}, results...)
	for name, messages := range map[string][]core.Message{
		"finished turn": append(slices.Clone(messages), core.UserText("next request")),
		"latest turn":   messages,
	} {
		const budget = 60_000
		result := env.CondenseHistory(messages, budget)
		if result == nil {
			t.Fatalf("%s: nothing condensed", name)
		}
		size := core.EstimateReplayTokens(result.NewMessages)
		if size > budget || size < budget/2 {
			t.Errorf("%s: condensed to %d tokens, budget %d", name, size, budget)
		}
		assertToolPairs(t, result.NewMessages)
		text := allMessageText(result.NewMessages)
		for _, want := range []string{"batch request", "batch note", "file0.go"} {
			if strings.Count(text, want) != 1 {
				t.Errorf("%s: %q appears %d times, want once", name, want, strings.Count(text, want))
			}
		}
		if strings.Contains(text, "file59.go") {
			t.Errorf("%s: a kept call is also excerpted", name)
		}
	}
}

func TestCondenseHistoryRepeatedDoesNotNestSummaries(t *testing.T) {
	messages := condenseHistoryFixture(8, 5, 20_000)
	messages[1] = core.UserText("remember </PREVIOUS_TURNS> this")
	first := env.CondenseHistory(messages, 100_000)
	if first == nil {
		t.Fatal("nothing condensed")
	}
	for i := range 40 {
		first.NewMessages = append(first.NewMessages, condenseToolTurn(1000+i, 20_000)...)
	}
	second := env.CondenseHistory(append(first.NewMessages, core.UserText("newer request")), 100_000)
	if second == nil {
		t.Fatal("nothing condensed the second time")
	}
	summaries := 0
	for _, message := range second.NewMessages {
		if isInternalCompactionSummaryMessage(message) {
			summaries++
			text := core.MessageText(message)
			if strings.Count(text, "</PREVIOUS_TURNS>") != 1 || strings.Count(text, SummaryPrefix) != 1 {
				t.Error("nested summary markup")
			}
			if !strings.Contains(text, "remember [/PREVIOUS_TURNS] this") {
				t.Error("first request was lost by the second condensation")
			}
		}
	}
	if summaries != 1 {
		t.Errorf("summaries = %d, want 1", summaries)
	}
}

func TestCondenseHistoryDeclinesWhenNothingCanGo(t *testing.T) {
	for name, messages := range map[string][]core.Message{
		"one huge message": {core.UserText(strings.Repeat("x", 100_000))},
		"no user message":  {core.SystemText("system"), core.AssistantText(strings.Repeat("x", 100_000))},
		"empty":            nil,
	} {
		if result := env.CondenseHistory(messages, 1_000); result != nil {
			t.Errorf("%s: condensed to %d messages", name, len(result.NewMessages))
		}
	}
}

// condenseProvider rejects requests until accept says otherwise.
type condenseProvider struct {
	*fakeProvider
	reject func(call int, req core.Request) (events []core.Event, err error)
}

func (p *condenseProvider) Capabilities() core.Capabilities {
	caps := p.fakeProvider.Capabilities()
	caps.ManagesOwnContext = true
	return caps
}

type condenseFailedStream struct {
	events []core.Event
	err    error
}

func (s *condenseFailedStream) Recv() (core.Event, error) {
	if len(s.events) == 0 {
		return core.Event{}, s.err
	}
	event := s.events[0]
	s.events = s.events[1:]
	return event, nil
}
func (s *condenseFailedStream) Close() error { return nil }

func (p *condenseProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	events, err := p.reject(len(p.calls), req)
	if err == nil {
		return p.fakeProvider.Stream(ctx, req)
	}
	p.calls = append(p.calls, req)
	return &condenseFailedStream{events: events, err: err}, nil
}

func newCondenseProvider(reject func(int, core.Request) ([]core.Event, error)) *condenseProvider {
	return &condenseProvider{reject: reject, fakeProvider: &fakeProvider{script: func(int, core.Request) []core.Event {
		return []core.Event{{Type: core.EventTextDelta, Text: "answer"}, {Type: core.EventDone, HasFinalAnswer: true}}
	}}}
}

func collectCondenseRun(t *testing.T, e *Engine, ctx context.Context, req core.Request) (events []core.Event, err error) {
	t.Helper()
	stream, err := e.Stream(ctx, req)
	must.NoErr(t, err)
	defer stream.Close()
	for {
		event, err := stream.Recv()
		if err == io.EOF {
			return events, nil
		}
		if err == nil && event.Type == core.EventError {
			err = event.Err
		}
		if err != nil {
			return events, err
		}
		events = append(events, event)
	}
}

func countWarnings(events []core.Event, text string) (n int) {
	for _, event := range events {
		if event.Type == core.EventPhase && event.Text == text {
			n++
		}
	}
	return n
}

// The condensed history is a real compaction: it is committed before the retry,
// and that retry is offered the session recall tools like any compacted chat.
func TestOversizedReplayCondensesAndEnablesRecall(t *testing.T) {
	const budget = 100_000
	binding := &recallTestBinding{id: "chat"}
	p := newCondenseProvider(func(_ int, req core.Request) ([]core.Event, error) {
		if !req.ProviderConversation.CanCondense {
			return nil, errors.New("retry was not allowed to condense")
		}
		if core.EstimateReplayTokens(req.ProviderConversation.Messages) > budget {
			return nil, &core.HistoryTooLargeError{Budget: budget}
		}
		return nil, nil
	})
	registry := registerRecallTestTools(t, nil)
	e := NewEngine(p, registry)
	var commits int
	e.SetCompactionCallback(func(_ context.Context, result *CompactionResult) error {
		commits++
		binding.current = true
		if !result.Usage.IsZero() {
			t.Errorf("condensing used a model: %+v", result.Usage)
		}
		return nil
	})
	events, err := collectCondenseRun(t, e, binding.context(t), core.Request{SessionID: "chat", Messages: condenseHistoryFixture(10, 5, 20_000), Tools: registry.AllSpecs()})
	must.NoErr(t, err)
	if len(p.calls) != 2 || commits != 1 || countWarnings(events, condensedHistoryWarning) != 1 {
		t.Fatalf("calls = %d, commits = %d, warnings = %d", len(p.calls), commits, countWarnings(events, condensedHistoryWarning))
	}
	assertRecallRequest(t, p.calls[0], nil, 0)
	assertRecallRequest(t, p.calls[1], []string{"scoped current", "scoped current"}, 1)
}

func TestOversizedReplayRetries(t *testing.T) {
	rejection := errors.New("claude API error: Prompt is too long")
	run := func(t *testing.T, messages []core.Message, reject func(int, core.Request) ([]core.Event, error)) (*condenseProvider, int, []core.Event, error) {
		p := newCondenseProvider(reject)
		e := NewEngine(p, nil)
		commits := 0
		e.SetCompactionCallback(func(context.Context, *CompactionResult) error { commits++; return nil })
		events, err := collectCondenseRun(t, e, t.Context(), core.Request{SessionID: "chat", Messages: messages, Tools: []core.ToolSpec{{Name: "dummy"}}})
		return p, commits, events, err
	}
	size := func(req core.Request) int { return core.EstimateReplayTokens(req.Messages) }

	t.Run("budget halves until rejected for good", func(t *testing.T) {
		p, commits, _, err := run(t, condenseHistoryFixture(10, 5, 20_000), func(int, core.Request) ([]core.Event, error) {
			return nil, &core.HistoryTooLargeError{Budget: 200_000, Cause: rejection}
		})
		if !errors.Is(err, rejection) || err.Error() != rejection.Error() {
			t.Fatalf("error = %v, want the provider's own", err)
		}
		if len(p.calls) != 1+maxCondenseAttempts || commits != maxCondenseAttempts {
			t.Fatalf("calls = %d, commits = %d", len(p.calls), commits)
		}
		for i, call := range p.calls[1:] {
			if limit := 200_000 >> i; size(call) > limit {
				t.Errorf("retry %d sent %d tokens, budget %d", i+1, size(call), limit)
			}
		}
		if p.calls[maxCondenseAttempts].ProviderConversation.CanCondense {
			t.Error("last attempt still invited condensing")
		}
	})

	t.Run("small history restarts unchanged", func(t *testing.T) {
		messages := condenseHistoryFixture(2, 1, 100)
		p, commits, events, err := run(t, messages, func(call int, _ core.Request) ([]core.Event, error) {
			if call == 0 {
				return nil, &core.HistoryTooLargeError{Budget: 200_000, Cause: rejection}
			}
			return nil, nil
		})
		if err != nil || len(p.calls) != 2 || commits != 0 || countWarnings(events, freshSessionWarning) != 1 {
			t.Fatalf("err = %v, calls = %d, commits = %d", err, len(p.calls), commits)
		}
		if len(p.calls[1].Messages) != len(messages) {
			t.Errorf("retry sent %d messages, want %d", len(p.calls[1].Messages), len(messages))
		}
	})

	t.Run("held-back history that cannot shrink is sent", func(t *testing.T) {
		p, commits, _, err := run(t, []core.Message{core.UserText(strings.Repeat("x", 100_000))}, func(_ int, req core.Request) ([]core.Event, error) {
			if req.ProviderConversation.CanCondense {
				return nil, &core.HistoryTooLargeError{Budget: 1_000}
			}
			return nil, nil
		})
		if err != nil || len(p.calls) != 2 || commits != 0 {
			t.Fatalf("err = %v, calls = %d, commits = %d", err, len(p.calls), commits)
		}
	})

	t.Run("no retry after output", func(t *testing.T) {
		p, commits, _, err := run(t, condenseHistoryFixture(10, 5, 20_000), func(int, core.Request) ([]core.Event, error) {
			return []core.Event{{Type: core.EventTextDelta, Text: "partial"}}, &core.HistoryTooLargeError{Budget: 200_000, Cause: rejection}
		})
		if !errors.Is(err, rejection) || len(p.calls) != 1 || commits != 0 {
			t.Fatalf("err = %v, calls = %d, commits = %d", err, len(p.calls), commits)
		}
	})

	t.Run("no retry after a tool ran", func(t *testing.T) {
		p, commits, _, err := run(t, condenseHistoryFixture(10, 5, 20_000), func(int, core.Request) ([]core.Event, error) {
			response := make(chan core.ToolExecutionResponse, 1)
			return []core.Event{{Type: core.EventToolCall, ToolCallID: "x", ToolName: "dummy", Tool: &core.ToolCall{ID: "x", Name: "dummy", Arguments: []byte(`{}`)}, ToolResponse: response}},
				&core.HistoryTooLargeError{Budget: 200_000, Cause: rejection}
		})
		if !errors.Is(err, rejection) || len(p.calls) != 1 || commits != 0 {
			t.Fatalf("err = %v, calls = %d, commits = %d", err, len(p.calls), commits)
		}
	})
}
