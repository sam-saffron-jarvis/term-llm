package chat

import (
	"encoding/json"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// RenderEventType identifies the type of render event
type RenderEventType int

const (
	// Message events (historical)
	RenderEventMessageAdded RenderEventType = iota
	RenderEventMessagesLoaded
	RenderEventMessagesClear

	// Streaming events
	RenderEventStreamStart
	RenderEventStreamText
	RenderEventStreamToolStart
	RenderEventStreamToolEnd
	RenderEventStreamImage
	RenderEventStreamDiff
	RenderEventStreamAskUserResult
	RenderEventStreamAttemptDiscard
	RenderEventStreamEnd
	RenderEventStreamError

	// UI events
	RenderEventResize
	RenderEventScroll
	RenderEventInvalidateCache
)

// RenderEvent represents an event that affects rendering.
// The renderer processes these events to update its internal state
// and produce the appropriate output.
type RenderEvent struct {
	Type RenderEventType

	// For streaming text events
	Text string

	// For streaming tool events
	ToolCallID       string
	ToolName         string
	ToolInfo         string
	ToolArgs         json.RawMessage
	ToolSuccess      bool
	ToolOutput       string
	ToolContentParts []core.ToolContentPart

	// For streaming image/diff events
	ImagePath     string
	DiffPath      string
	DiffOld       string
	DiffNew       string
	DiffLine      int
	DiffOperation string

	// For ask user results
	AskUserSummary string

	// For resize events
	Width  int
	Height int

	// For error events
	Err error
}
