package chat

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/term-llm/term-llm/internal/agents"
	appmemory "github.com/term-llm/term-llm/internal/app/memory"
	"github.com/term-llm/term-llm/internal/app/runtime"
	appserve "github.com/term-llm/term-llm/internal/app/serve"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/modelpolicy"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/skills"
	"github.com/term-llm/term-llm/internal/tui/chat"
)

type chatPromptPreparation struct {
	ticket       *appserve.SessionInputTicket
	selected     *appserve.SessionInputSelection
	pinnedPrompt *string
	promptFrozen bool
	forcePrompt  bool
	binding      appserve.SessionInputBinding
}

func (p *chatPromptPreparation) fail() {
	if p != nil && p.ticket != nil {
		p.ticket.Fail()
	}
}

func prepareChatPromptWindow(ctx context.Context, store session.Store, sess *session.Session, effectiveAgent, runtimeDir string, forcePrompt bool) (chatPromptPreparation, error) {
	if sess == nil {
		return chatPromptPreparation{}, nil
	}
	if _, supported := session.AsSessionInputRefresher(store); !supported {
		return chatPromptPreparation{}, nil
	}
	binding := appserve.InputBinding(effectiveAgent, runtimeDir)
	var (
		ticket *appserve.SessionInputTicket
		err    error
	)
	if forcePrompt {
		ticket, err = appserve.ProcessSessionInputs().AcquireFresh(ctx, store, sess.ID, binding)
	} else {
		ticket, err = appserve.ProcessSessionInputs().Acquire(ctx, store, sess.ID, binding)
	}
	if err != nil {
		return chatPromptPreparation{}, err
	}
	prep := chatPromptPreparation{
		ticket:      ticket,
		selected:    ticket.Selected(),
		forcePrompt: forcePrompt,
		binding:     binding,
	}
	if !forcePrompt {
		if prep.selected != nil && prep.selected.PromptFrozen {
			pinned := prep.selected.Prompt
			prep.pinnedPrompt = &pinned
			prep.promptFrozen = true
		} else if pinned, hit, durErr := appserve.ResolveOrSeedDurablePrompt(ctx, store, sess.ID, binding); durErr != nil {
			ticket.Fail()
			return chatPromptPreparation{}, durErr
		} else if hit {
			prep.pinnedPrompt = &pinned
			prep.promptFrozen = true
		}
	}
	return prep, nil
}

func finalizeChatSkillPrompt(basePrompt string, setup *skills.Setup, prep chatPromptPreparation) string {
	if prep.promptFrozen {
		return basePrompt
	}
	return appserve.InjectSkillsMetadata(basePrompt, setup)
}

func refreshChatPreloadedPrompt(prompt string, setup *skills.Setup, prep chatPromptPreparation) string {
	if prep.promptFrozen {
		return prompt
	}
	return setup.RefreshPreloadedInstructions(prompt)
}

func commitChatPromptWindow(ctx context.Context, store session.Store, sess *session.Session, prep chatPromptPreparation, instructions, toolsSetting string) (string, string, error) {
	if prep.ticket == nil || sess == nil {
		return instructions, toolsSetting, nil
	}
	if prep.ticket.Owner() {
		refresher, _ := session.AsSessionInputRefresher(store)
		refreshCtx := session.WithPromptWindowRefreshCommit(ctx, session.NormalizePromptWindowBinding(prep.binding.Agent, prep.binding.Dir), prep.forcePrompt)
		result, err := refresher.RefreshSessionInputs(refreshCtx, sess.ID, instructions, toolsSetting, appserve.EqualSessionTools)
		if err != nil {
			return "", "", err
		}
		instructions = result.Prompt
		toolsSetting = result.Tools
		prep.ticket.Finish(appserve.SessionInputSelection{
			BasePrompt:   instructions,
			Prompt:       instructions,
			Tools:        toolsSetting,
			PromptFrozen: true,
		})
	}
	sess.Tools = toolsSetting
	return instructions, toolsSetting, nil
}

func installChatSessionInputsObserver(model *chat.Model, store session.Store, alreadyPrepared bool, updateCompactionPrompt func(string)) {
	if _, supported := session.AsSessionInputRefresher(store); !supported {
		return
	}
	registering := true
	model.SetSessionInputsObserver(func(bound *session.Session, prompt, toolsSetting string) {
		updateCompactionPrompt(prompt)
		if registering && alreadyPrepared {
			return
		}
		appserve.RegisterOwnedSessionInputs(store, bound, appserve.SessionInputSelection{BasePrompt: prompt, Prompt: prompt, Tools: toolsSetting, PromptFrozen: true})
	})
	registering = false
}

func newChatCompactionPromptHook(
	r *chatInvocation,
	launchCfg *config.Config,
	rawConfigInstructions string,
	liveState func() (modelpolicy.Policy, runpkg.ParentModel),
	liveSkills func() *skills.Setup,
	agentName string,
	memoryPaths appmemory.Paths,
	initialPrompt string,
	cliSystemSet bool,
	cliSystemMsg string,
	warnings io.Writer,
) (chat.CompactionPromptFunc, func(string)) {
	var mu sync.Mutex
	currentPrompt := initialPrompt
	updateCurrent := func(prompt string) {
		mu.Lock()
		currentPrompt = prompt
		mu.Unlock()
	}
	hook := func(ctx context.Context, store session.Store, sess *session.Session, full []session.Message, result *engine.CompactionResult, overridden bool, overridePrompt string) ([]session.Message, int, *session.Session, string, bool, error) {
		if store == nil || sess == nil || !session.SupportsPromptWindow(store) {
			updated, activeStart, refreshed, err := session.ApplyCompaction(ctx, store, sess, full, result)
			return updated, activeStart, refreshed, "", false, err
		}
		effectiveAgent := strings.TrimSpace(sess.Agent)
		if effectiveAgent == "" {
			effectiveAgent = strings.TrimSpace(agentName)
		}
		dir := runtime.EffectiveSessionDirectory(sess)
		binding := appserve.InputBinding(effectiveAgent, dir)

		mu.Lock()
		nextPrompt := currentPrompt
		mu.Unlock()
		if overridden {
			nextPrompt = overridePrompt
		} else {
			rendered, renderErr := renderFreshChatCompactionPrompt(r, launchCfg, rawConfigInstructions, liveState, liveSkills, effectiveAgent, dir, memoryPaths, cliSystemSet, cliSystemMsg)
			if renderErr != nil {
				if warnings != nil {
					fmt.Fprintf(warnings, "warning: compaction prompt re-render failed; retaining previous prompt: %v\n", renderErr)
				}
			} else {
				nextPrompt = rendered
			}
		}

		compactCtx := session.WithCompactionPromptWindow(ctx, store, nextPrompt, session.NormalizePromptWindowBinding(binding.Agent, binding.Dir))
		updated, activeStart, refreshed, err := session.ApplyCompaction(compactCtx, store, sess, full, result)
		if err != nil {
			return updated, activeStart, refreshed, "", false, err
		}
		if result != nil {
			result.SetSystemPrompt(nextPrompt)
		}
		updateCurrent(nextPrompt)
		appserve.ProcessSessionInputs().UpdatePrompt(store, sess.ID, binding, nextPrompt)
		return updated, activeStart, refreshed, nextPrompt, true, nil
	}
	return hook, updateCurrent
}

func renderFreshChatCompactionPrompt(
	r *chatInvocation,
	launchCfg *config.Config,
	rawConfigInstructions string,
	liveState func() (modelpolicy.Policy, runpkg.ParentModel),
	liveSkills func() *skills.Setup,
	effectiveAgent, dir string,
	memoryPaths appmemory.Paths,
	cliSystemSet bool,
	cliSystemMsg string,
) (string, error) {
	cfg := launchCfg
	configInstructions := rawConfigInstructions
	if r != nil && r.deps.LoadConfig != nil {
		loaded, err := r.deps.LoadConfig()
		if err != nil {
			return "", fmt.Errorf("reload config for compaction prompt: %w", err)
		}
		if loaded == nil {
			return "", fmt.Errorf("reload config for compaction prompt: nil config")
		}
		cfg = loaded
		configInstructions = loaded.Chat.Instructions
	}
	if cfg == nil {
		cfg = &config.Config{}
	}
	var loadedAgent *agents.Agent
	if effectiveAgent != "" {
		var err error
		loadedAgent, err = runtime.LoadPersistedAgent(effectiveAgent, cfg)
		if err != nil {
			return "", err
		}
		if loadedAgent == nil {
			return "", fmt.Errorf("agent not found: %s", effectiveAgent)
		}
	}
	var providerKey, modelName string
	if liveState != nil {
		_, parent := liveState()
		providerKey, modelName = parent.Provider, parent.Model
	}
	runtimeDir, err := appserve.CanonicalRuntimeDir(dir)
	if err != nil {
		return "", err
	}
	systemMsg := ""
	if cliSystemSet {
		systemMsg = cliSystemMsg
	}
	basePrompt, err := appserve.ResolveSessionPrompt(cfg, loadedAgent, appserve.CLIFlags{
		ActiveProvider:   providerKey,
		ActiveModel:      modelName,
		SystemMessage:    systemMsg,
		SystemMessageSet: cliSystemSet,
		Platform:         "chat",
		MemoryPaths:      memoryPaths,
	}, configInstructions, runtimeDir, providerKey, modelName)
	if err != nil {
		return "", err
	}
	var skillsSetup *skills.Setup
	if liveSkills != nil {
		skillsSetup = liveSkills()
	}
	return appserve.InjectSkillsMetadata(basePrompt, skillsSetup), nil
}

func (r *chatInvocation) newRuntimeSystemContextResolver(
	launchCfg *config.Config,
	rawConfigInstructions string,
	initialAgent *agents.Agent,
	initialSessionID string,
	currentSessionID func() string,
	memoryPaths appmemory.Paths,
) func(*agents.Agent, string, string, string) (chat.RuntimeSystemContext, error) {
	return func(targetAgent *agents.Agent, providerKey, modelName, dir string) (chat.RuntimeSystemContext, error) {
		freshCfg, freshInstructions := launchCfg, rawConfigInstructions
		if r != nil && r.deps.LoadConfig != nil {
			loaded, err := r.deps.LoadConfig()
			if err != nil {
				return chat.RuntimeSystemContext{}, err
			}
			if loaded != nil {
				freshCfg, freshInstructions = loaded, loaded.Chat.Instructions
			}
		}
		freshAgent := targetAgent
		if targetAgent != nil {
			if ref := strings.TrimSpace(agents.Reference(targetAgent)); ref != "" {
				loaded, err := runtime.LoadPersistedAgent(ref, freshCfg)
				if err != nil {
					return chat.RuntimeSystemContext{}, err
				}
				if loaded != nil {
					freshAgent = loaded
				}
			}
		}
		systemMessage := ""
		if targetAgent == initialAgent && r != nil && r.opts.Changed.System && currentSessionID != nil && currentSessionID() == initialSessionID {
			systemMessage = r.opts.SystemMessage
		}
		return r.resolveChatRuntimeSystemContextWithConfig(freshCfg, freshAgent, providerKey, modelName, dir, freshInstructions, systemMessage, memoryPaths)
	}
}
