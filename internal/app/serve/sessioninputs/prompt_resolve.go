package sessioninputs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/term-llm/term-llm/internal/agents"
	appmemory "github.com/term-llm/term-llm/internal/app/memory"
	"github.com/term-llm/term-llm/internal/config"
	memorydb "github.com/term-llm/term-llm/internal/memory"
	"github.com/term-llm/term-llm/internal/tools"
)

var (
	builtinAgentFileIncludePattern = regexp.MustCompile(`\{\{\s*file\s*:`)
	builtinAgentResourceDirPattern = regexp.MustCompile(`\{\{\s*resource_dir\s*\}\}`)
)

// PromptResolveInput carries the inputs needed to resolve tools or expand a
// fresh application system prompt without coupling to the serve package.
type PromptResolveInput struct {
	ActiveProvider     string
	ActiveModel        string
	SystemMessage      string
	SystemMessageSet   bool
	Files              []string
	Platform           string
	MemoryPaths        appmemory.Paths
	ConfigInstructions string
	RuntimeDir         string
	Provider           string
	Model              string
}

func applyActiveLLM(activeProvider, activeModel, provider, model string) (string, string) {
	if active := strings.TrimSpace(activeProvider); active != "" {
		return active, strings.TrimSpace(activeModel)
	}
	return provider, model
}

// ResolveTools computes the effective local tool list fresh from explicit CLI
// overrides or agent configuration. Tools are never snapshotted across turns.
func ResolveTools(agent *agents.Agent, toolsFlag string, toolsSet bool) string {
	if toolsSet || toolsFlag != "" {
		return toolsFlag
	}
	if agent == nil {
		return ""
	}
	if agent.HasEnabledList() {
		return strings.Join(agent.Tools.Enabled, ",")
	}
	if agent.HasDisabledList() {
		allTools := tools.StandardToolNames()
		enabledTools := agent.GetEnabledTools(allTools, tools.LegacyDisabledName)
		return strings.Join(enabledTools, ",")
	}
	return ""
}

// ResolvePrompt expands a fresh application system prompt (CLI > agent > config,
// plus AGENTS.md and insights). It is skipped whenever a session has a frozen
// pinned prompt so broken/deleted includes never break resume.
func ResolvePrompt(cfg *config.Config, agent *agents.Agent, in PromptResolveInput) (string, error) {
	provider, model := in.Provider, in.Model
	var agentName string
	var insightsExpansion bool
	var insightsMaxTokens int
	if agent != nil {
		if agent.Provider != "" {
			provider = agent.Provider
		}
		if agent.Model != "" {
			model = agent.Model
		}
		agentName = agent.Name
		insightsExpansion = agent.Memory.InsightsExpansion
		insightsMaxTokens = agent.Memory.InsightsMaxTokens
	}
	provider, model = applyActiveLLM(in.ActiveProvider, in.ActiveModel, provider, model)
	fileTrackingEnabled := cfg != nil && cfg.FileTracking.Enabled

	var systemPrompt string
	var err error
	if in.SystemMessageSet || in.SystemMessage != "" {
		systemPrompt, err = expandDirectPrompt(in.SystemMessage, in, provider, model, fileTrackingEnabled, "--system")
	} else {
		systemPrompt, err = resolveAgentOrConfigPrompt(agent, in, provider, model, fileTrackingEnabled)
	}
	if err != nil {
		return "", err
	}

	return InjectInsightsMetadata(systemPrompt, agentName, insightsExpansion, insightsMaxTokens, in.MemoryPaths), nil
}

func expandDirectPrompt(template string, in PromptResolveInput, provider, model string, fileTracking bool, label string) (string, error) {
	templateCtx := agents.NewTemplateContextForTemplateInDir(template, in.RuntimeDir).
		WithFiles(in.Files).WithPlatform(in.Platform).WithLLM(provider, model).WithFileTracking(fileTracking)
	expanded, err := ExpandSystemPromptWithIncludes(template, templateCtx, in.RuntimeDir, in.RuntimeDir)
	if err != nil {
		return "", fmt.Errorf("expand %s prompt: %w", label, err)
	}
	return expanded, nil
}

func resolveAgentOrConfigPrompt(agent *agents.Agent, in PromptResolveInput, provider, model string, fileTracking bool) (string, error) {
	if agent != nil {
		projectInstructions := ""
		if agent.ShouldLoadProjectInstructions() {
			projectInstructions = agents.DiscoverProjectInstructionsInDir(in.RuntimeDir, provider, model)
		}
		if strings.TrimSpace(agent.SystemPrompt) != "" || projectInstructions != "" {
			var prompt string
			if strings.TrimSpace(agent.SystemPrompt) != "" {
				templateCtx, includeBaseDir, err := AgentPromptTemplateContextAndBaseDirInDir(agent, in.Files, in.RuntimeDir)
				if err != nil {
					return "", fmt.Errorf("prepare agent system prompt context: %w", err)
				}
				templateCtx = templateCtx.WithPlatform(in.Platform).WithLLM(provider, model).WithFileTracking(fileTracking)
				expanded, err := ExpandSystemPromptWithIncludes(agent.SystemPrompt, templateCtx, includeBaseDir, in.RuntimeDir)
				if err != nil {
					return "", fmt.Errorf("expand agent system prompt: %w", err)
				}
				prompt = expanded
			}
			if projectInstructions != "" {
				if strings.TrimSpace(prompt) == "" {
					prompt = projectInstructions
				} else {
					prompt += "\n\n---\n\n" + projectInstructions
				}
			}
			return prompt, nil
		}
	}
	return expandDirectPrompt(in.ConfigInstructions, in, provider, model, fileTracking, "config system")
}

// InjectInsightsMetadata appends agent insights when configured.
func InjectInsightsMetadata(instructions, agentName string, enabled bool, maxTokens int, paths appmemory.Paths) string {
	if !enabled || strings.TrimSpace(agentName) == "" {
		return instructions
	}
	store, err := appmemory.OpenStore(paths)
	if err != nil {
		return instructions
	}
	defer store.Close()

	expander := memorydb.NewInsightsExpander(store, agentName, maxTokens)
	insights := strings.TrimSpace(expander.Expand(context.Background(), ""))
	if insights == "" {
		return instructions
	}
	if strings.TrimSpace(instructions) == "" {
		return insights
	}
	return strings.TrimRight(instructions, "\n") + "\n\n" + insights
}

// SplitTrailingInsightsBlock separates a trailing <insights> block from head.
func SplitTrailingInsightsBlock(instructions string) (head, insights string) {
	idx := strings.LastIndex(instructions, "<insights>\n")
	if idx == -1 {
		return instructions, ""
	}
	candidate := instructions[idx:]
	end := strings.LastIndex(candidate, "</insights>")
	if end == -1 {
		return instructions, ""
	}
	end += len("</insights>")
	if strings.TrimSpace(candidate[end:]) != "" {
		return instructions, ""
	}
	return strings.TrimRight(instructions[:idx], "\n"), candidate[:end]
}

// ExpandSystemPromptWithIncludes resolves {{file:...}} includes and templates.
func ExpandSystemPromptWithIncludes(prompt string, templateCtx agents.TemplateContext, baseDir string, runtimeDirs ...string) (string, error) {
	withIncludes, err := agents.ExpandFileIncludes(prompt, agents.IncludeOptions{
		BaseDir:       baseDir,
		MaxDepth:      agents.DefaultIncludeMaxDepth,
		AllowAbsolute: true,
	})
	if err != nil {
		return "", err
	}
	runtimeDir := ""
	if len(runtimeDirs) > 0 {
		runtimeDir = runtimeDirs[0]
	}
	templateCtx = templateContextForExpandedPrompt(withIncludes, templateCtx, runtimeDir)
	return agents.ExpandTemplate(withIncludes, templateCtx), nil
}

func templateContextForExpandedPrompt(prompt string, base agents.TemplateContext, runtimeDirs ...string) agents.TemplateContext {
	runtimeDir := ""
	if len(runtimeDirs) > 0 {
		runtimeDir = runtimeDirs[0]
	}
	var ctx agents.TemplateContext
	if strings.TrimSpace(runtimeDir) == "" {
		ctx = agents.NewTemplateContextForTemplate(prompt)
	} else {
		ctx = agents.NewTemplateContextForTemplateInDir(prompt, runtimeDir)
	}
	ctx.Files = base.Files
	ctx.FileCount = base.FileCount
	ctx.ResourceDir = base.ResourceDir
	ctx.Platform = base.Platform
	ctx.Provider = base.Provider
	ctx.Model = base.Model
	ctx.ProviderModel = base.ProviderModel
	ctx.FileTracking = base.FileTracking
	return ctx
}

// CanonicalRuntimeDir resolves runtimeDir (or process CWD) to a cleaned,
// symlink-resolved absolute directory.
func CanonicalRuntimeDir(runtimeDir string) (string, error) {
	runtimeDir = strings.TrimSpace(runtimeDir)
	if runtimeDir == "" {
		var err error
		runtimeDir, err = systemPromptCWDBaseDir()
		if err != nil {
			return "", err
		}
	}
	abs, err := filepath.Abs(runtimeDir)
	if err != nil {
		return "", fmt.Errorf("resolve session working directory %q: %w", runtimeDir, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolve session working directory %q: %w", abs, err)
	}
	return filepath.Clean(resolved), nil
}

func systemPromptCWDBaseDir() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve working directory for system prompt includes: %w", err)
	}
	return cwd, nil
}

func builtinAgentPromptNeedsExtractedResources(prompt string) bool {
	return builtinAgentResourceDirPattern.MatchString(prompt) || builtinAgentFileIncludePattern.MatchString(prompt)
}

// AgentPromptTemplateContextAndBaseDir builds the template context and include
// base dir for agent in process CWD.
func AgentPromptTemplateContextAndBaseDir(agent *agents.Agent, files []string) (agents.TemplateContext, string, error) {
	cwd, err := systemPromptCWDBaseDir()
	if err != nil {
		return agents.TemplateContext{}, "", err
	}
	return AgentPromptTemplateContextAndBaseDirInDir(agent, files, cwd)
}

// AgentPromptTemplateContextAndBaseDirInDir builds the template context and
// include base dir for agent in runtimeDir.
func AgentPromptTemplateContextAndBaseDirInDir(agent *agents.Agent, files []string, runtimeDir string) (agents.TemplateContext, string, error) {
	templateCtx := agents.NewTemplateContextForTemplateInDir(agent.SystemPrompt, runtimeDir).WithFiles(files)

	if agent.Source == agents.SourceBuiltin {
		if !builtinAgentPromptNeedsExtractedResources(agent.SystemPrompt) {
			return templateCtx, runtimeDir, nil
		}
		resourceDir, err := agents.ExtractBuiltinResources(agent.Name)
		if err != nil {
			return agents.TemplateContext{}, "", fmt.Errorf("extract builtin resources for %q: %w", agent.Name, err)
		}
		return templateCtx.WithResourceDir(resourceDir), resourceDir, nil
	}

	baseDir := strings.TrimSpace(agent.SourcePath)
	if baseDir == "" {
		return templateCtx, runtimeDir, nil
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return agents.TemplateContext{}, "", fmt.Errorf("resolve agent source path %q: %w", baseDir, err)
	}
	return templateCtx, absBase, nil
}
