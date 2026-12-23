package serve

import (
	"context"
	"fmt"
	"log"
	"strings"

	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/session"
)

func (rt *serveRuntime) applyFrozenPrompt(prompt string) {
	if rt == nil {
		return
	}
	rt.systemPrompt, rt.baseSystemPrompt, rt.promptFrozen = prompt, prompt, true
	if rt.settings != nil {
		rt.settings.SystemPrompt = prompt
	}
}

func (rt *serveRuntime) ownsPromptWindow() bool {
	return rt != nil && rt.store != nil && rt.platform == "web" && rt.compactionCB == nil && rt.inputs.Load() != nil && session.SupportsPromptWindow(rt.store)
}

func (rt *serveRuntime) prepareCompactionPrompt(ctx context.Context, sessionID string) (context.Context, string, SessionInputBinding, bool) {
	if !rt.ownsPromptWindow() {
		return ctx, "", SessionInputBinding{}, false
	}
	binding, nextPrompt := rt.promptBinding, rt.systemPrompt
	if rt.promptRenderer != nil {
		if rendered, err := rt.promptRenderer(ctx); err != nil {
			log.Printf("[serve] compaction prompt re-render failed for %s; retaining previous prompt: %v", sessionID, err)
		} else {
			nextPrompt = rendered
		}
	}
	pinCtx := session.WithCompactionPromptWindow(ctx, rt.store, nextPrompt, session.NormalizePromptWindowBinding(binding.Agent, binding.Dir))
	return pinCtx, nextPrompt, binding, true
}

func (rt *serveRuntime) publishCompactedPrompt(sessionID string, binding SessionInputBinding, prompt string) {
	rt.applyFrozenPrompt(prompt)
	if updated := ProcessSessionInputs().UpdatePrompt(rt.store, sessionID, binding, prompt); updated != nil {
		rt.inputs.Store(updated)
	}
}

// Resolve only prompt inputs at a host boundary. The live skill setup has
// already admitted (or rejected) its tools. A newly constructed setup has not.
func (r *cmdRunner) newCompactionPromptRenderer(rt *serveRuntime, override string) func(context.Context) (string, error) {
	cfg := r.baseCfg
	_, _, instructions, _ := r.commandConfig(cfg)
	cli := CLIFlags{SystemMessage: r.defaults.SystemMessage, SystemMessageSet: r.defaults.SystemMessageSet, Platform: rt.platform, MemoryPaths: r.defaults.MemoryPaths}
	if strings.TrimSpace(override) != "" {
		cli.SystemMessage = override
	}
	return func(ctx context.Context) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		binding := rt.promptBinding
		agent, err := appruntime.LoadPersistedAgent(binding.Agent, cfg)
		if err != nil {
			return "", err
		}
		if binding.Agent != "" && agent == nil {
			return "", fmt.Errorf("agent not found: %s", binding.Agent)
		}
		dir, err := CanonicalRuntimeDir(binding.Dir)
		if err != nil {
			return "", err
		}
		flags := cli
		flags.ActiveProvider, flags.ActiveModel = rt.providerKey, rt.defaultModel
		if rt.sessionMeta != nil {
			flags.ActiveProvider = firstNonEmptyString(rt.sessionMeta.ProviderKey, flags.ActiveProvider)
			flags.ActiveModel = firstNonEmptyString(rt.sessionMeta.Model, flags.ActiveModel)
		}
		prompt, err := ResolveSessionPrompt(cfg, agent, flags, instructions, dir, flags.ActiveProvider, flags.ActiveModel)
		if err != nil {
			return "", err
		}
		return InjectSkillsMetadata(prompt, rt.skillsSetup), nil
	}
}
