package engine

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

// applyToolOutputTruncation applies global and compaction truncation limits
// to all textual tool output, including structured content parts. Global limit
// fires first (typically stricter), then compaction limit as a safety net.
func (e *Engine) applyToolOutputTruncation(output core.ToolOutput) core.ToolOutput {
	e.callbackMu.RLock()
	maxChars := e.maxToolOutputChars
	cc := e.compactionConfig
	e.callbackMu.RUnlock()

	if output.PreserveJSON {
		limit := maxChars
		if cc != nil && cc.MaxToolResultChars > 0 && (limit <= 0 || cc.MaxToolResultChars < limit) {
			limit = cc.MaxToolResultChars
		}
		return projectCellOutput(output, limit)
	}
	if maxChars > 0 {
		output = core.TruncateToolOutput(output, maxChars)
	}
	if cc != nil && cc.MaxToolResultChars > 0 {
		output = core.TruncateToolOutput(output, cc.MaxToolResultChars)
	}
	return output
}

// getCompactionCallback returns the current compaction callback under read lock.
func (e *Engine) getCompactionCallback() CompactionCallback {
	e.callbackMu.RLock()
	cb := e.onCompaction
	e.callbackMu.RUnlock()
	return cb
}

// estimatedTokens returns the estimated input token count for the next API
// call. Uses total_tokens (input+output) from the last API response as the exact
// baseline through the last assistant turn, then adds heuristic estimates only
// for messages structurally appended after that assistant turn.
func (e *Engine) estimatedTokens(messages []core.Message) int {
	return e.EstimateTokens(messages)
}

// nonSystemMessages returns all messages that are not system messages.
func nonSystemMessages(messages []core.Message) []core.Message {
	var result []core.Message
	for _, msg := range messages {
		if msg.Role != core.RoleSystem {
			result = append(result, msg)
		}
	}
	return result
}

// IsToolAllowed checks if a tool can be executed under current restrictions.
func (e *Engine) IsToolAllowed(name string) bool {
	e.allowedMu.RLock()
	defer e.allowedMu.RUnlock()
	return e.allowedTools == nil || e.allowedTools[name]
}

const indirectVisionInstruction = "Uploaded images are represented as local file-path references for this text-only model. When visual content matters, call the view_image tool with the referenced file_path and, if useful, a focused question. Do not claim to have inspected an image unless you have called view_image or the user-provided text is sufficient."

func (e *Engine) prepareProviderRequest(req core.Request) core.Request {
	return e.prepareProviderRequestWithContext(req, false)
}

func (e *Engine) prepareProviderRequestWithContext(req core.Request, recall bool) core.Request {
	prepared := req
	prepared.Messages = ProjectProviderMessages(req.Messages, e.IndirectVision(), canCallToolNamed(req, "view_image"))
	turnContext := e.codeModeTurnContext(req.SessionID)
	if recall {
		prepared.IncludeDeveloperInContinuation = true
		turnContext = append(turnContext, core.Message{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: recallCue}}})
	}
	prepared.ProviderConversation = &core.ProviderConversation{
		Messages:    prepared.Messages,
		TurnContext: turnContext,
	}
	prepared.Messages = core.WithTurnContext(prepared.Messages, turnContext)
	return prepared
}

func canCallToolNamed(req core.Request, name string) bool {
	if !hasToolNamed(req.Tools, name) || req.ToolChoice.Mode == core.ToolChoiceNone {
		return false
	}
	return req.ToolChoice.Mode != core.ToolChoiceName || strings.EqualFold(strings.TrimSpace(req.ToolChoice.Name), name)
}

func providerSafeRequestMessages(messages []core.Message) []core.Message {
	var output []core.Message
	for index, message := range messages {
		needsRewrite := false
		for _, part := range message.Parts {
			if part.PromptExcerpt != nil || part.Type == core.PartDisplayText || part.Type == core.PartConversationStart || part.Type == core.PartPlatformContext || part.Type == core.PartSkillActivation || part.Type == core.PartAgentMention || part.Type == core.PartDiffComment || part.Type == core.PartGoalSteering || part.Type == core.PartJobNotification || part.Type == core.PartStallGuardNudge {
				needsRewrite = true
				break
			}
		}
		if !needsRewrite {
			if output != nil {
				output = append(output, message)
			}
			continue
		}
		if output == nil {
			output = append([]core.Message(nil), messages[:index]...)
		}
		copyMessage := message
		copyMessage.Parts = make([]core.Part, 0, len(message.Parts))
		for _, part := range message.Parts {
			switch part.Type {
			case core.PartDisplayText, core.PartConversationStart, core.PartPlatformContext, core.PartSkillActivation, core.PartDiffComment, core.PartGoalSteering, core.PartJobNotification, core.PartStallGuardNudge:
				continue
			case core.PartAgentMention:
				part.Type = core.PartText
			}
			part.PromptExcerpt = nil
			copyMessage.Parts = append(copyMessage.Parts, part)
		}
		if len(copyMessage.Parts) > 0 {
			output = append(output, copyMessage)
		}
	}
	if output == nil {
		return messages
	}
	return output
}

// ProjectProviderMessages builds the stable prefix shared by main requests and
// boundary forks. The latter must match the provider's digest before branching.
func ProjectProviderMessages(messages []core.Message, indirect, canViewImage bool) []core.Message {
	p := imageProjection{indirect: indirect, canViewImage: canViewImage, remainingBytes: math.MaxInt, remainingImages: math.MaxInt}
	messages = p.projectImages(providerSafeRequestMessages(core.WithoutMessageAuthors(messages)))
	if p.references {
		return prependIndirectVisionInstruction(messages)
	}
	return messages
}

type imageProjection struct {
	indirect, canViewImage, helper                bool
	remainingBytes, remainingImages, markerTokens int
	references                                    bool // the main request needs view_image instructions
}

func helperImageProjection(indirect bool) imageProjection {
	return imageProjection{indirect: indirect, helper: true, remainingBytes: uploadstore.MaxAttachmentBytes, remainingImages: 16}
}

// ProjectHelperToolImages admits tool images within the remaining token and
// encoded byte budgets. A zero token budget omits images without reading them.
func ProjectHelperToolImages(messages []core.Message, indirect bool, tokens, maxBytes int) []core.Message {
	p := helperImageProjection(indirect)
	p.remainingImages = min(p.remainingImages, tokens/HelperImageTokens)
	p.remainingBytes = min(p.remainingBytes, maxBytes)
	return p.projectImages(messages)
}

func (p *imageProjection) projectImages(messages []core.Message) []core.Message {
	var out []core.Message
	for i, msg := range messages {
		var parts []core.Part
		for j, part := range msg.Parts {
			switch {
			case part.Type == core.PartToolResult && part.ToolResult != nil:
				result := p.projectToolImages(part.ToolResult)
				if result == part.ToolResult {
					continue
				}
				part.ToolResult = result
			case part.Type == core.PartImage && !p.helper && p.indirect && msg.Role == core.RoleUser:
				if !p.canViewImage {
					part = core.Part{Type: core.PartText, Text: "[user image omitted: text-only request]"}
					break
				}
				if !uploadstore.IsUploadPath(part.ImagePath) {
					if path, ok := uploadstore.SaveImageDataToUploads(part.ImageData); ok {
						part.ImagePath = path
					}
				}
				p.references = p.references || strings.TrimSpace(part.ImagePath) != ""
				part = core.Part{Type: core.PartText, Text: imageReferenceText(part)}
			case part.Type == core.PartImage && !p.helper && !p.indirect && needsImageData(part.ImagePath, part.ImageData):
				part.ImageData = uploadstore.HydrateImage(part.ImagePath, part.ImageData)
				if part.ImageData == nil {
					part = core.Part{Type: core.PartText, Text: unavailableImageText(part.ImagePath)}
				}
			default:
				continue
			}
			if parts == nil {
				parts = slices.Clone(msg.Parts)
			}
			parts[j] = part
		}
		if parts != nil {
			if out == nil {
				out = slices.Clone(messages)
			}
			out[i].Parts = parts
		}
	}
	if out == nil {
		return messages
	}
	return out
}

func (p *imageProjection) projectToolImages(result *core.ToolResult) *core.ToolResult {
	out := result
	replaced, hasText := false, false
	for i, item := range result.ContentParts {
		if item.Type != core.ToolContentPartImageData {
			hasText = hasText || (item.Type == core.ToolContentPartText && item.Text != "")
			continue
		}
		projected := p.projectToolImage(item)
		if projected == item {
			continue
		}
		if out == result {
			clone := *result
			clone.ContentParts = slices.Clone(result.ContentParts)
			out = &clone
		}
		out.ContentParts[i] = projected
		replaced = replaced || projected.Type == core.ToolContentPartText
	}
	// ToolResultTextContent normally falls back to Content for image-only
	// results. A replacement marker must not hide that original summary.
	if replaced && !hasText && result.Content != "" {
		out.ContentParts = slices.Insert(out.ContentParts, 0, core.ToolContentPart{Type: core.ToolContentPartText, Text: result.Content})
	}
	return out
}

func (p *imageProjection) projectToolImage(item core.ToolContentPart) core.ToolContentPart {
	marker := func(text string) core.ToolContentPart {
		p.markerTokens += EstimateTokens(text)
		return core.ToolContentPart{Type: core.ToolContentPartText, Text: text}
	}
	const unavailable = "[image unavailable: saved tool image could not be read]"
	if p.indirect {
		if !p.canViewImage {
			return marker("[tool image omitted: text-only request]")
		}
		path := strings.TrimSpace(item.ImagePath)
		if item.ImageData != nil && strings.TrimSpace(item.ImageData.Base64) != "" {
			path, _ = uploadstore.EnsureToolImageUploadPath(path, item.ImageData)
		}
		if !uploadstore.IsUploadPath(path) {
			return marker(unavailable)
		}
		p.references = true
		return core.ToolContentPart{Type: core.ToolContentPartText, Text: fmt.Sprintf("[Tool image: %s — use view_image with this file_path to inspect it.]", path)}
	}
	const omitted = "[tool image omitted: helper budget]"
	if p.remainingImages <= 0 {
		return marker(omitted)
	}
	image, overBudget := uploadstore.ResolveToolImage(item, p.remainingBytes)
	if overBudget {
		return marker(omitted)
	}
	if image == nil {
		return marker(unavailable)
	}
	if p.helper {
		p.remainingBytes -= len(image.Base64)
		p.remainingImages--
	}
	item.ImageData = image
	item.ImagePath = ""
	return item
}

func needsImageData(path string, image *core.ToolImageData) bool {
	return strings.TrimSpace(path) != "" && (image == nil || strings.TrimSpace(image.Base64) == "")
}

func unavailableImageText(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return "[image unavailable: saved file could not be read]"
	}
	return fmt.Sprintf("[image unavailable: saved file could not be read at %s]", path)
}

func prependIndirectVisionInstruction(messages []core.Message) []core.Message {
	for _, msg := range messages {
		if msg.Role == core.RoleDeveloper && strings.Contains(core.CollectTextParts(msg.Parts), "Uploaded images are represented as local file-path references") {
			return messages
		}
	}
	instruction := core.Message{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: indirectVisionInstruction}}}
	insertAt := 0
	for insertAt < len(messages) && messages[insertAt].Role == core.RoleSystem {
		insertAt++
	}
	return slices.Insert(slices.Clip(messages), insertAt, instruction)
}

func imageReferenceText(part core.Part) string {
	path := strings.TrimSpace(part.ImagePath)
	media := ""
	if part.ImageData != nil && strings.TrimSpace(part.ImageData.MediaType) != "" {
		media = " (" + strings.TrimSpace(part.ImageData.MediaType) + ")"
	}
	if path == "" {
		return fmt.Sprintf("[User uploaded an image%s, but no local file path is available for view_image.]", media)
	}
	return fmt.Sprintf("[User uploaded image: %s%s — use view_image with this file_path to inspect it.]", path, media)
}

// PrepareCompactionContext lets available request-context tools attach
// request-only restoration state after durable compaction is generated. Callers
// use this for manual compaction paths; automatic engine compaction calls it
// with the already-filtered request specs.
func (e *Engine) PrepareCompactionContext(ctx context.Context, sessionID string, specs []core.ToolSpec, result *CompactionResult) error {
	if e == nil || e.provider == nil || result == nil || !e.provider.Capabilities().ToolCalls {
		return nil
	}
	specs = e.FilterAllowedToolSpecs(specs)
	for _, spec := range specs {
		tool, ok := e.tools.Get(spec.Name)
		if !ok {
			continue
		}
		contextTool, ok := tool.(RequestContextTool)
		if !ok {
			continue
		}
		if err := contextTool.PrepareCompactionContext(ctx, sessionID, result); err != nil {
			return fmt.Errorf("restore %s context after compaction: %w", spec.Name, err)
		}
	}
	return nil
}

func (e *Engine) prepareRequestContext(ctx context.Context, req *core.Request) {
	if e == nil || req == nil {
		return
	}
	for _, spec := range req.Tools {
		tool, ok := e.tools.Get(spec.Name)
		if !ok {
			continue
		}
		contextTool, ok := tool.(RequestContextTool)
		if !ok {
			continue
		}
		before := e.tools.AllSpecs()
		messages, err := contextTool.PrepareRequestContext(ctx, req.SessionID, req.Messages)
		if err != nil {
			// Restored tool state is an optional context enhancement. A stale or
			// temporarily unavailable state store must not prevent the request.
			runtimeoutput.Warn("request context restoration failed; continuing without it", "tool", spec.Name, "error", err)
			continue
		}
		req.Messages = messages
		// Context preparation may register skill capabilities before the run starts.
		for _, added := range e.tools.AllSpecs() {
			if e.canAppendContextTool(before, req.Tools, added.Name) {
				req.Tools = append(req.Tools, added)
			}
		}
	}
}
