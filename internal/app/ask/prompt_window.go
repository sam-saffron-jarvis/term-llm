package ask

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/term-llm/term-llm/internal/agents"
	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	appserve "github.com/term-llm/term-llm/internal/app/serve"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/skills"
)

func finalizeAskSkillPrompt(prompt string, skillsSetup *skills.Setup, promptFrozen bool) string {
	if promptFrozen {
		return prompt
	}
	prompt = skillsSetup.RefreshPreloadedInstructions(prompt)
	return appserve.InjectSkillsMetadata(prompt, skillsSetup)
}

func newAskCompactionHooks(cfg *config.Config, opts Options, sess **session.Session, settings appserve.SessionSettings, skillsSetup *skills.Setup, currentPrompt *string, stderr io.Writer, record func(*engineCompactionResult)) CompactionHooks {
	agentRef := ""
	if sess != nil && *sess != nil {
		agentRef = strings.TrimSpace((*sess).Agent)
	}
	binding := appserve.InputBinding(agentRef, settings.BaseDir)
	return CompactionHooks{
		Record:        record,
		CurrentPrompt: currentPrompt,
		Binding:       binding,
		Stderr:        stderr,
		RenderPrompt: func(ctx context.Context) (string, error) {
			curAgentRef := agentRef
			runtimeDir := settings.BaseDir
			if sess != nil && *sess != nil {
				if a := strings.TrimSpace((*sess).Agent); a != "" {
					curAgentRef = a
				}
				if d := appruntime.EffectiveSessionDirectory(*sess); d != "" {
					if canonical, err := appserve.CanonicalRuntimeDir(d); err == nil {
						runtimeDir = canonical
					}
				}
			}
			var loadedAgent *agents.Agent
			var err error
			if curAgentRef != "" {
				loadedAgent, err = appruntime.LoadPersistedAgent(curAgentRef, cfg)
				if err != nil {
					return "", err
				}
				if loadedAgent == nil {
					return "", fmt.Errorf("agent not found: %s", curAgentRef)
				}
			}
			promptProvider, promptModel := appruntime.ActiveLLMFlags(cfg)
			basePrompt, err := appserve.ResolveSessionPrompt(cfg, loadedAgent, appserve.CLIFlags{
				Provider:         opts.Provider,
				ActiveProvider:   promptProvider,
				ActiveModel:      promptModel,
				SystemMessage:    opts.SystemMessage,
				SystemMessageSet: opts.Changed.System,
				Files:            opts.Files,
				Platform:         "console",
				MemoryPaths:      settings.MemoryPaths,
			}, cfg.Ask.Instructions, runtimeDir, cfg.Ask.Provider, cfg.Ask.Model)
			if err != nil {
				return "", err
			}
			setup := skillsSetup
			if setup == nil && cfg != nil {
				agentSkills := ""
				if loadedAgent != nil {
					agentSkills = loadedAgent.Skills
				}
				setup = appserve.SetupSkillsInDir(&cfg.Skills, opts.Skills, agentSkills, io.Discard, runtimeDir)
			}
			return appserve.InjectSkillsMetadata(basePrompt, setup), nil
		},
	}
}
