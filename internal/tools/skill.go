package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	codemodetool "github.com/term-llm/term-llm/internal/codemode/tool"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/skills"
)

// ActivateSkillToolName is the tool spec name.
const ActivateSkillToolName = "activate_skill"

// ActivateSkillArgs are the arguments for the activate_skill tool.
type ActivateSkillArgs struct {
	Name   string `json:"name"`
	Prompt string `json:"prompt,omitempty"`
}

// SkillActivatedCallback is called after a skill is activated. The presence bit
// distinguishes an omitted allowlist (inherit all runtime tools) from an
// explicitly empty allowlist (allow no callable tools).
type SkillActivatedCallback func(allowedTools []string, present bool)

// SkillToolsRegisteredCallback is called when a skill with declared tools is activated.
// It receives the skill's tool definitions and the skill's source directory,
// allowing the caller to register the tools with the engine dynamically.
type SkillToolsRegisteredCallback func(defs []skills.SkillToolDef, skillDir string)

// ActivateSkillTool implements the activate_skill tool.
type ActivateSkillTool struct {
	registry         *skills.Registry
	approval         *ApprovalManager
	loadMCP          mcp.SkillLoader
	onActivated      SkillActivatedCallback
	onToolsActivated SkillToolsRegisteredCallback
	context          skills.SessionContext
	codemodetool.ActivationAdmission
}

// NewActivateSkillTool creates a new activate_skill tool.
func NewActivateSkillTool(registry *skills.Registry, approval *ApprovalManager) *ActivateSkillTool {
	return &ActivateSkillTool{
		registry: registry,
		approval: approval,
	}
}

// SetOnActivated sets a callback that's called when a skill is activated.
func (t *ActivateSkillTool) SetOnActivated(cb SkillActivatedCallback) {
	t.onActivated = cb
}

// SetOnToolsActivated sets a callback that's called when a skill with declared tools is activated.
// The callback receives the tool definitions and the skill's directory so the caller
// can register them with the engine.
func (t *ActivateSkillTool) SetOnToolsActivated(cb SkillToolsRegisteredCallback) {
	t.onToolsActivated = cb
}

// Spec returns the tool specification.
func (t *ActivateSkillTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name: ActivateSkillToolName,
		Description: `Activate a skill to load its specialized instructions and capabilities.
Skills provide domain-specific knowledge and guidelines for completing tasks.

Usage:
- Use the skill name from the <available_skills> list
- Optionally provide a prompt for task-specific context
- The skill's full instructions will be loaded and returned
- Use bundled resources (references/, scripts/, assets/) as needed`,
		Schema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name": map[string]interface{}{
					"type":        "string",
					"description": "The skill name to activate (from available_skills list)",
				},
				"prompt": map[string]interface{}{
					"type":        "string",
					"description": "Optional task-specific context to include with the skill",
				},
			},
			"required":             []string{"name"},
			"additionalProperties": false,
		},
	}
}

// Execute runs the activate_skill tool.
func (t *ActivateSkillTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	var a ActivateSkillArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return core.TextOutput(t.formatError(ErrInvalidParams, fmt.Sprintf("failed to parse arguments: %v", err))), nil
	}

	// Validate skill name
	if a.Name == "" {
		return core.TextOutput(t.formatError(ErrInvalidParams, "skill name is required")), nil
	}

	activation, err := skills.NewActivator(t.registry).Activate(skills.ActivationRequest{
		Name:   a.Name,
		Origin: skills.SkillActivationModel,
	})
	if err != nil {
		var activationErr *skills.ActivationError
		if errors.As(err, &activationErr) {
			switch activationErr.Kind {
			case skills.ActivationNotFound:
				return core.TextOutput(t.formatError(ErrFileNotFound, activationErr.Error())), nil
			case skills.ActivationDisabledForOrigin:
				return core.TextOutput(t.formatError(ErrPermissionDenied, activationErr.Error())), nil
			default:
				return core.TextOutput(t.formatError(ErrInvalidParams, activationErr.Error())), nil
			}
		}
		return core.TextOutput(t.formatError(ErrExecutionFailed, err.Error())), nil
	}

	return t.finishActivation(ctx, activation, a.Prompt, true)
}

func (t *ActivateSkillTool) finishActivation(ctx context.Context, activation *skills.Activation, prompt string, model bool) (core.ToolOutput, error) {
	// Register skill-declared tools first so a present allowed-tools filter can
	// include the validated tools it declares.
	if t.onToolsActivated != nil && len(activation.ToolDefs) > 0 {
		t.onToolsActivated(activation.ToolDefs, activation.BaseDir)
	}
	admitted, err := codemodetool.Admitted(t.AdmitCodeModule(activation)) // no code mode: activate without it
	if err != nil {
		return core.ToolOutput{}, err
	}

	// Notify on every activation so an omitted allowlist clears a restriction
	// left by the prior model-activated skill. Explicit empty remains restrictive.
	if model && t.onActivated != nil {
		t.onActivated(activation.AllowedTools, activation.AllowedToolsPresent)
	}

	response := codemodetool.ActivationInstructions(activation, prompt, admitted)
	response += t.loadMCP.Notes(ctx, activation.MCP)
	t.context.Activated(core.SessionIDFromContext(ctx), activation.Skill.Name, response)
	return core.TextOutput(response), nil
}

// Preview returns a short description of the tool call.
func (t *ActivateSkillTool) Preview(args json.RawMessage) string {
	var a ActivateSkillArgs
	if err := json.Unmarshal(args, &a); err != nil || a.Name == "" {
		return ""
	}
	return fmt.Sprintf("Activating skill: %s", a.Name)
}

// formatError formats an error for the LLM.
func (t *ActivateSkillTool) formatError(errType ToolErrorType, message string) string {
	payload := ToolPayload{Output: message, Error: NewToolError(errType, message)}
	return payload.ToJSON()
}

// PrepareRequestContext preloads inline references, not leading slash invocations.
func (t *ActivateSkillTool) PrepareRequestContext(ctx context.Context, req *core.Request) error {
	req.Messages = t.context.Insert(req.SessionID, req.Messages, latestRequest(req.Messages), latestCompaction(req.Messages), func(name string) (string, error) {
		activation, err := skills.NewActivator(t.registry).Preload(name)
		if err != nil {
			return "", err
		}
		output, err := t.finishActivation(core.ContextWithSessionID(ctx, req.SessionID), activation, "", false)
		return output.Content, err
	})
	return nil
}

// latestRequest returns what the user said last, or "" when a compaction left
// only its summary of that. The engine adds user messages of its own.
func latestRequest(messages []core.Message) string {
	for _, message := range slices.Backward(messages) {
		text := core.MessageText(message)
		if !core.IsPrompt(message) || core.IsStallGuardNudgeMessage(message) || engine.IsCompactionControlPromptText(text) {
			continue
		}
		if engine.IsInternalCompactionSummaryText(text) {
			break
		}
		return text
	}
	return ""
}

// SetSessionRecords lets preloaded instructions survive a restart.
func (t *ActivateSkillTool) SetSessionRecords(records func() core.SessionRecords) {
	t.context.SetRecords(records)
}

// ResetSessionState also handles out-of-band transcript changes such as undo.
func (t *ActivateSkillTool) ResetSessionState(sessionID string) {
	t.context.Reset(sessionID)
}

// SetSkillMCPLoader binds the session loader before execution.
func (t *ActivateSkillTool) SetSkillMCPLoader(load mcp.SkillLoader) { t.loadMCP = load }
