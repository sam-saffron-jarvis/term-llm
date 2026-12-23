package ask

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/tools"
)

// outputToolContext tracks the active request history and its routing ID as a
// pair. The output finalizer runs separately from the engine that compacts it.
type outputToolContext struct {
	mu  sync.Mutex
	req core.Request
}

func newOutputToolContext(req core.Request) *outputToolContext {
	req.Messages = append([]core.Message(nil), req.Messages...)
	return &outputToolContext{req: req}
}

func (c *outputToolContext) request() core.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	req := c.req
	req.Messages = append([]core.Message(nil), req.Messages...)
	return req
}

func (c *outputToolContext) appendMessages(messages ...core.Message) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.req.Messages = append(c.req.Messages, messages...)
}

func (c *outputToolContext) applyCompaction(result *engine.CompactionResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.req.Messages = append([]core.Message(nil), result.NewMessages...)
	c.req.CacheRoutingID = result.EnsureCacheRoutingID()
}

func (p *PersistenceCallbacks) WrapOutputTool(output *outputToolContext) {
	response, turn, compact := p.ResponseCompleted, p.TurnCompleted, p.Compaction
	p.ResponseCompleted = func(ctx context.Context, turnIndex int, message core.Message, metrics core.TurnMetrics) error {
		if response != nil {
			if err := response(ctx, turnIndex, message, metrics); err != nil {
				return err
			}
		}
		output.appendMessages(message)
		return nil
	}
	p.TurnCompleted = func(ctx context.Context, turnIndex int, messages []core.Message, metrics core.TurnMetrics) error {
		output.appendMessages(messages...)
		if turn != nil {
			return turn(ctx, turnIndex, messages, metrics)
		}
		return nil
	}
	p.Compaction = func(ctx context.Context, result *engine.CompactionResult) error {
		if compact != nil {
			if err := compact(ctx, result); err != nil {
				return err
			}
		}
		if result != nil {
			output.applyCompaction(result)
		}
		return nil
	}
}

func EnsureOutputToolCaptured(ctx context.Context, provider core.Provider, registry *engine.ToolRegistry, baseReq core.Request, outputTool *tools.SetOutputTool, assistantText string) error {
	if outputTool == nil || outputTool.Captured() {
		return nil
	}
	if err := runOutputToolFinalization(ctx, provider, registry, baseReq, outputTool, assistantText); err != nil {
		return err
	}
	if !outputTool.Captured() {
		return fmt.Errorf("output tool %q was not called", outputTool.Name())
	}
	return nil
}

func runOutputToolFinalization(ctx context.Context, provider core.Provider, registry *engine.ToolRegistry, baseReq core.Request, outputTool *tools.SetOutputTool, assistantText string) error {
	if outputTool == nil || outputTool.Captured() {
		return nil
	}
	if registry == nil {
		registry = engine.NewToolRegistry()
		registry.Register(outputTool)
	}

	toolName := outputTool.Name()
	messages := append([]core.Message{}, baseReq.Messages...)
	if strings.TrimSpace(assistantText) != "" {
		messages = append(messages, core.AssistantText(assistantText))
	}

	const maxFinalizationAttempts = 3
	var lastErr error
	for attempt := 1; attempt <= maxFinalizationAttempts; attempt++ {
		attemptMessages := append([]core.Message{}, messages...)
		attemptMessages = append(attemptMessages, core.UserText(outputToolFinalizationPrompt(toolName, attempt)))

		finalEngine := engine.NewEngine(provider, registry)
		finalReq := core.Request{
			Model:             baseReq.Model,
			SessionID:         baseReq.SessionID,
			CacheRoutingID:    baseReq.CacheRoutingID,
			WorkingDir:        baseReq.WorkingDir,
			Messages:          attemptMessages,
			Tools:             []core.ToolSpec{outputTool.Spec()},
			ToolChoice:        core.ToolChoice{Mode: core.ToolChoiceAuto},
			ParallelToolCalls: false,
			MaxTurns:          3,
			MaxOutputTokens:   baseReq.MaxOutputTokens,
			Debug:             baseReq.Debug,
			DebugRaw:          baseReq.DebugRaw,
		}
		if provider.Capabilities().SupportsToolChoice {
			finalReq.ToolChoice = core.ToolChoice{Mode: core.ToolChoiceName, Name: toolName}
		}

		finalizerText, err := drainOutputToolFinalizationStream(ctx, finalEngine, finalReq, outputTool, toolName)
		if err == nil && outputTool.Captured() {
			return nil
		}
		if err != nil {
			lastErr = err
		}
		if outputTool.Captured() {
			return nil
		}
		if strings.TrimSpace(finalizerText) != "" {
			messages = append(messages, core.AssistantText(finalizerText))
		}
	}

	if lastErr != nil && !isOutputToolFinalizationMiss(lastErr) {
		return fmt.Errorf("output tool finalization failed: %w", lastErr)
	}
	return fmt.Errorf("output tool %q was not called after %d finalization attempts", toolName, maxFinalizationAttempts)
}

func outputToolFinalizationPrompt(toolName string, attempt int) string {
	if attempt <= 1 {
		return fmt.Sprintf(
			"The task is DONE. Do not continue investigating. Do not inspect files. Do not call research, shell, read, edit, search, or any other work tool. Your previous answer is complete, but you failed to return it through the configured output tool %q. You MUST now make exactly one tool call: call %s with the final answer. Do not write prose before or after the tool call.",
			toolName,
			toolName,
		)
	}
	return fmt.Sprintf(
		"FINALIZATION RETRY %d: Your previous response still did not call the required output tool. This is a protocol error. The only valid response is exactly one tool call to %s. Do not output text. Do not explain. Do not call any other tool. Call %s now with the final answer.",
		attempt,
		toolName,
		toolName,
	)
}

func drainOutputToolFinalizationStream(ctx context.Context, finalEngine *engine.Engine, finalReq core.Request, outputTool *tools.SetOutputTool, toolName string) (string, error) {
	stream, err := finalEngine.Stream(ctx, finalReq)
	if err != nil {
		if outputTool.Captured() && isOutputToolFinalizationMiss(err) {
			return "", nil
		}
		if !outputTool.Captured() && isOutputToolFinalizationMiss(err) {
			return "", fmt.Errorf("output tool %q was not called", toolName)
		}
		return "", err
	}
	defer stream.Close()

	var text strings.Builder
	for {
		event, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			if outputTool.Captured() && isOutputToolFinalizationMiss(err) {
				break
			}
			if !outputTool.Captured() && isOutputToolFinalizationMiss(err) {
				return text.String(), fmt.Errorf("output tool %q was not called", toolName)
			}
			return text.String(), err
		}
		if event.Type == core.EventTextDelta && event.Text != "" {
			text.WriteString(event.Text)
		}
		if event.Type == core.EventError && event.Err != nil {
			if outputTool.Captured() && isOutputToolFinalizationMiss(event.Err) {
				break
			}
			if !outputTool.Captured() && isOutputToolFinalizationMiss(event.Err) {
				return text.String(), fmt.Errorf("output tool %q was not called", toolName)
			}
			return text.String(), event.Err
		}
	}

	if !outputTool.Captured() {
		return text.String(), fmt.Errorf("output tool %q was not called", toolName)
	}
	return text.String(), nil
}

func isOutputToolFinalizationMiss(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "agentic loop ended unexpectedly") || engine.IsMaxTurnsExceeded(err) || strings.Contains(msg, "no more turns configured") || strings.Contains(msg, "output tool") && strings.Contains(msg, "was not called")
}

func ensureOutputToolSpec(specs []core.ToolSpec, outputSpec core.ToolSpec) []core.ToolSpec {
	if outputSpec.Name == "" {
		return append([]core.ToolSpec(nil), specs...)
	}
	out := append([]core.ToolSpec(nil), specs...)
	for _, spec := range out {
		if spec.Name == outputSpec.Name {
			return out
		}
	}
	return append(out, outputSpec)
}
