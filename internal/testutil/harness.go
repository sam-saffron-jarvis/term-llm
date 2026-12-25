package testutil

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
)

// EngineHarness provides a test harness for engine-level testing without TUI.
type EngineHarness struct {
	Provider *mockprovider.MockProvider
	Engine   *engine.Engine
	Registry *engine.ToolRegistry
	Screen   *ScreenCapture

	// Recorded data
	TextOutput strings.Builder
	ToolCalls  []core.ToolCall
	Events     []core.Event
}

// NewEngineHarness creates a new engine test harness.
func NewEngineHarness() *EngineHarness {
	provider := mockprovider.NewMockProvider("test-mock")
	registry := engine.NewToolRegistry()

	h := &EngineHarness{
		Provider: provider,
		Registry: registry,
		Screen:   NewScreenCapture(),
	}

	h.Engine = engine.NewEngine(provider, registry)
	return h
}

// AddTool registers a tool with the engine.
func (h *EngineHarness) AddTool(tool core.Tool) {
	h.Registry.Register(tool)
}

// AddMockTool creates and registers a simple mock tool.
func (h *EngineHarness) AddMockTool(name, result string) *MockTool {
	tool := NewMockTool(name, result)
	h.Registry.Register(tool)
	return tool
}

// Stream runs a streaming request and collects all output.
func (h *EngineHarness) Stream(ctx context.Context, req core.Request) (string, error) {
	h.Screen.Enable()
	defer h.Screen.Disable()

	stream, err := h.Engine.Stream(ctx, req)
	if err != nil {
		return "", err
	}
	defer stream.Close()

	var textBuilder strings.Builder
	var phase string

	for {
		event, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return textBuilder.String(), err
		}

		h.Events = append(h.Events, event)

		switch event.Type {
		case core.EventTextDelta:
			textBuilder.WriteString(event.Text)
			h.TextOutput.WriteString(event.Text)
			// Capture screen state after each text update
			h.Screen.Capture(textBuilder.String(), phase)

		case core.EventToolCall:
			if event.Tool != nil {
				h.ToolCalls = append(h.ToolCalls, *event.Tool)
			}

		case core.EventToolExecStart:
			if event.ToolName != "" {
				phase = fmt.Sprintf("%s: %s", event.ToolName, event.ToolInfo)
			} else {
				phase = "Thinking"
			}

		case core.EventError:
			if event.Err != nil {
				return textBuilder.String(), event.Err
			}
		}
	}

	// Final capture
	h.Screen.Capture(textBuilder.String(), "Done")

	return textBuilder.String(), nil
}

// Run is an alias for Stream that returns the text output.
func (h *EngineHarness) Run(ctx context.Context, req core.Request) (string, error) {
	return h.Stream(ctx, req)
}

// DumpScreen prints the final screen for debugging.
func (h *EngineHarness) DumpScreen() {
	h.Screen.RenderPlain()
}

// SaveFrames saves all frames to a directory.
func (h *EngineHarness) SaveFrames(dir string) error {
	return h.Screen.SaveFrames(dir)
}

// EnableScreenCapture enables screen capture.
func (h *EngineHarness) EnableScreenCapture() {
	h.Screen.Enable()
}
