package opencompat

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// compatToolState accumulates streamed OpenAI-compatible tool-call deltas
// and produces completed ToolCall values once the stream finishes.
type compatToolState struct {
	byIndex            map[int]*toolCallState
	order              []int
	implicitByPosition map[int]int
	nextImplicitIndex  int
	hasImplicitIndex   bool
}

type toolCallState struct {
	id   string
	name string
	args strings.Builder
}

func newCompatToolState() *compatToolState {
	return &compatToolState{
		byIndex:            make(map[int]*toolCallState),
		implicitByPosition: make(map[int]int),
		nextImplicitIndex:  -1,
	}
}

func (s *compatToolState) Add(calls []oaiToolCall) {
	for pos, call := range calls {
		idx := 0
		if call.Index != nil {
			idx = *call.Index
			if mappedIdx, ok := s.implicitByPosition[pos]; ok && mappedIdx < 0 {
				idx = mappedIdx
			}
		} else {
			s.hasImplicitIndex = true
			var ok bool
			idx, ok = s.implicitByPosition[pos]
			if !ok {
				idx = s.nextImplicitIndex
				s.nextImplicitIndex--
				s.implicitByPosition[pos] = idx
			}
		}
		state, ok := s.byIndex[idx]
		if !ok {
			state = &toolCallState{}
			s.byIndex[idx] = state
			s.order = append(s.order, idx)
		}
		if call.ID != "" {
			state.id = call.ID
		}
		if call.Function.Name != "" {
			state.name = call.Function.Name
		}
		if call.Function.Arguments != "" {
			state.args.WriteString(call.Function.Arguments)
		}
	}
}

func (s *compatToolState) Validate() error {
	if len(s.order) == 0 {
		return nil
	}
	for _, idx := range s.order {
		state := s.byIndex[idx]
		if state == nil {
			continue
		}
		if strings.TrimSpace(state.id) == "" {
			return fmt.Errorf("OpenAI-compatible stream missing tool call id for tool call %d", idx)
		}
		if strings.TrimSpace(state.name) == "" {
			return fmt.Errorf("OpenAI-compatible stream missing tool name for tool call %d", idx)
		}
	}
	return nil
}

func (s *compatToolState) HasInvalidArguments() bool {
	for _, idx := range s.order {
		state := s.byIndex[idx]
		if state == nil {
			continue
		}
		args := strings.TrimSpace(state.args.String())
		if args != "" && !json.Valid([]byte(args)) {
			return true
		}
	}
	return false
}

func (s *compatToolState) Calls() []ToolCall {
	if len(s.order) == 0 {
		return nil
	}
	order := append([]int(nil), s.order...)
	if !s.hasImplicitIndex {
		sort.Ints(order)
	}
	calls := make([]ToolCall, 0, len(order))
	for _, idx := range order {
		state := s.byIndex[idx]
		if state == nil {
			continue
		}
		args, invalid := core.SanitizeToolArguments(state.args.String(), true, false, "")
		calls = append(calls, ToolCall{
			ID:               state.id,
			Name:             state.name,
			Arguments:        args,
			InvalidArguments: invalid,
		})
	}
	return calls
}

func emitCompatUsage(send eventSender, lastUsage *Usage) error {
	if lastUsage != nil {
		return send.Send(Event{Type: EventUsage, Use: lastUsage})
	}
	return nil
}

func sanitizeCompatToolArgs(raw json.RawMessage) string {
	args := strings.TrimSpace(string(raw))
	if args == "" || !json.Valid([]byte(args)) {
		return "{}"
	}
	return args
}

func finishCompatToolStream(send eventSender, providerName string, maxOutputTokens int, sawDone, sawToolCallsFinish, sawVisibleText bool, termination *ChatTermination, toolState *compatToolState, lastUsage *Usage) error {
	// Check the authoritative output limit before [DONE].
	if termination.sawLength {
		if len(toolState.order) > 0 {
			if err := emitCompatUsage(send, lastUsage); err != nil {
				return err
			}
			return &OutputLimitError{Provider: providerName, Limit: maxOutputTokens, TruncTool: true}
		}
		if !sawVisibleText {
			if err := emitCompatUsage(send, lastUsage); err != nil {
				return err
			}
			return &OutputLimitError{Provider: providerName, Limit: maxOutputTokens}
		}
	}

	if !sawDone && !sawToolCallsFinish && !termination.sawLength {
		if err := emitCompatUsage(send, lastUsage); err != nil {
			return err
		}
		return &StreamIncompleteError{Transport: providerName + " SSE", Terminal: "[DONE]"}
	}
	if err := toolState.Validate(); err != nil {
		if usageErr := emitCompatUsage(send, lastUsage); usageErr != nil {
			return usageErr
		}
		if !sawDone {
			return &StreamIncompleteError{Transport: providerName + " SSE", Terminal: "[DONE]", Err: err}
		}
		return err
	}
	if !sawDone && toolState.HasInvalidArguments() {
		if err := emitCompatUsage(send, lastUsage); err != nil {
			return err
		}
		return &StreamIncompleteError{Transport: providerName + " SSE", Terminal: "[DONE]"}
	}
	for _, call := range toolState.Calls() {
		if err := send.Send(Event{Type: EventToolCall, Tool: &call}); err != nil {
			return err
		}
	}
	if err := emitCompatUsage(send, lastUsage); err != nil {
		return err
	}
	if !sawDone && !termination.sawLength {
		return &StreamIncompleteError{Transport: providerName + " SSE", Terminal: "[DONE]"}
	}
	return send.Send(Event{Type: EventDone, TerminationReason: termination.Reason()})
}
