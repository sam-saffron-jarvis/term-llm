package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/term-llm/term-llm/internal/agents"
	appmemory "github.com/term-llm/term-llm/internal/app/memory"
	"github.com/term-llm/term-llm/internal/app/runtime"
	runapproval "github.com/term-llm/term-llm/internal/app/runtime/approval"
	bootstrap "github.com/term-llm/term-llm/internal/app/runtime/bootstrap"
	apphub "github.com/term-llm/term-llm/internal/app/serve/hub"
	servejobs "github.com/term-llm/term-llm/internal/app/serve/jobs"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/modelpolicy"
	runpkg "github.com/term-llm/term-llm/internal/run"
)

type JobsV2LLMConfig = servejobs.LLMConfig

type jobsLLMHost struct{}

func (jobsLLMHost) JobSessionName(job servejobs.Job) string {
	return apphub.DelegationSessionName(job.Labels)
}
func (jobsLLMHost) JobDelegationID(labels json.RawMessage) string {
	return apphub.DelegationIDFromJobLabels(labels)
}

func newServeJobsV2Manager(cfgSource func() *config.Config, workers int, approval runapproval.ResolvedMode, notifyDone jobsV2RunDoneNotifier, sessionStore runtime.SessionStoreOverrides, paths appmemory.Paths, opts Options, debugRaw bool) (*jobsV2Manager, error) {
	return newJobsV2ManagerWithNotifier("", workers, newServeJobsExecutorWithConfig(cfgSource, approval, sessionStore, paths, opts, debugRaw), notifyDone)
}

func cloneConfigForServeJob(src *config.Config) *config.Config {
	return runtime.CloneConfig(src)
}

// jobLLMServeDefaults captures serve-command-level flag values that act as
// fallbacks for a job's own (more specific) runner config. A job that omits a
// parity field inherits the serve-level default, preserving prior behavior.
type jobLLMServeDefaults struct {
	Provider      string
	Tools         string
	ReadDirs      []string
	WriteDirs     []string
	ShellAllow    []string
	MCP           string
	SystemMessage string
	MaxTurns      int
	Search        bool
	NoSearch      bool
	MemoryPaths   appmemory.Paths
}

// applyJobLLMProviderModel applies the job's provider/model selection onto jobCfg,
// reusing the same override machinery as `ask` and spawn_runner.go.
//
// The job's provider behaves like `ask`'s --provider: it may carry a
// provider:model form and takes precedence over the serve-level --provider
// (serveProviderFlag) when set. The job's model is an additional override applied
// last, so it wins as the most specific selector for the active provider.
func applyJobLLMProviderModel(jobCfg *config.Config, cfg servejobs.LLMConfig, serveProviderFlag, agentProvider, agentModel string) error {
	providerFlag := strings.TrimSpace(cfg.Provider)
	if providerFlag == "" {
		providerFlag = serveProviderFlag
	}
	if err := bootstrap.ApplyProviderOverridesWithAgent(jobCfg, jobCfg.Ask.Provider, jobCfg.Ask.Model, providerFlag, agentProvider, agentModel); err != nil {
		return err
	}
	if model := strings.TrimSpace(cfg.Model); model != "" {
		if err := runtime.ApplyAgentModelOverride(jobCfg, model); err != nil {
			return fmt.Errorf("apply model override %q: %w", model, err)
		}
	}
	return nil
}

// resolveJobLLMSettings merges a job's runner config with the serve-level defaults
// into the final SessionSettings and user prompt. Every parity field on
// jobsV2LLMConfig is optional; an omitted field falls back to the serve default so
// existing jobs resolve to exactly the same settings as before.
//
// cwd is rooted WITHOUT os.Chdir: the jobs server runs many runs concurrently in
// one process, so a global chdir would race every other run. Instead, cwd is
// appended to the read/write tool roots and set as the shell tool's working
// directory (exec.Cmd.Dir).
func resolveJobLLMSettings(jobCfg *config.Config, agent *agents.Agent, cfg servejobs.LLMConfig, def jobLLMServeDefaults) (SessionSettings, string, error) {
	toolsFlag := def.Tools
	if strings.TrimSpace(cfg.Tools) != "" {
		toolsFlag = cfg.Tools
	}
	systemMessage := def.SystemMessage
	if strings.TrimSpace(cfg.SystemMessage) != "" {
		systemMessage = cfg.SystemMessage
	}
	providerFlag := strings.TrimSpace(cfg.Provider)
	if providerFlag == "" {
		providerFlag = def.Provider
	}
	maxTurns := def.MaxTurns
	maxTurnsSet := false
	if cfg.MaxTurns > 0 {
		maxTurns = cfg.MaxTurns
		maxTurnsSet = true
	}
	// CLI flags replace (not extend) agent dirs, so combine the serve-level dirs
	// with the job's extra dirs before handing them to ResolveSettingsInDir.
	readDirs := append(append([]string{}, def.ReadDirs...), cfg.ReadDir...)
	writeDirs := append(append([]string{}, def.WriteDirs...), cfg.WriteDir...)

	settings, err := ResolveSettingsInDir(jobCfg, agent, CLIFlags{
		Provider:        providerFlag,
		Tools:           toolsFlag,
		ReadDirs:        readDirs,
		WriteDirs:       writeDirs,
		ShellAllow:      def.ShellAllow,
		MCP:             def.MCP,
		SystemMessage:   systemMessage,
		MaxTurns:        maxTurns,
		MaxTurnsSet:     maxTurnsSet,
		MaxOutputTokens: cfg.MaxOutputTokens,
		Search:          def.Search || cfg.Search,
		NoSearch:        def.NoSearch && !cfg.Search,
		Platform:        runpkg.PlatformJob,
		MemoryPaths:     def.MemoryPaths,
	}, jobCfg.Ask.Provider, jobCfg.Ask.Model, jobCfg.Ask.Instructions, jobCfg.Ask.MaxTurns, 50, cfg.Cwd)
	if err != nil {
		return SessionSettings{}, "", err
	}
	if strings.TrimSpace(cfg.Cwd) != "" {
		settings.PrimaryWorkspace = settings.BaseDir
	}

	return settings, cfg.Instructions, nil
}

func ServeJobsRunnerOptions(opts Options, debugRaw bool, approval runapproval.ResolvedMode, sessionStore runtime.SessionStoreOverrides, paths appmemory.Paths) cmdRunnerOptions {
	return cmdRunnerOptions{
		Provider:         opts.Provider,
		Tools:            opts.Tools,
		ReadDirs:         append([]string(nil), opts.ReadDirs...),
		WriteDirs:        append([]string(nil), opts.WriteDirs...),
		ShellAllow:       append([]string(nil), opts.ShellAllow...),
		MCP:              opts.MCP,
		SystemMessage:    opts.SystemMessage,
		MaxTurns:         opts.MaxTurns,
		Search:           opts.Search,
		NoSearch:         opts.NoSearch,
		NativeSearch:     opts.NativeSearch,
		NoNativeSearch:   opts.NoNativeSearch,
		ApprovalMode:     approval.Mode,
		ApprovalModeSet:  true,
		ApprovalSource:   approval.Source,
		ApprovalHeadless: true,
		Debug:            opts.Debug,
		DebugRaw:         debugRaw,
		ErrWriter:        io.Discard,
		SessionStore:     sessionStore,
		MemoryPaths:      paths,
	}
}

func NewServeJobsExecutor(baseCfg *config.Config, approval runapproval.ResolvedMode, sessionStore runtime.SessionStoreOverrides, paths appmemory.Paths, opts Options, debugRaw bool) servejobs.LLMExecutor {
	return newServeJobsExecutorWithConfig(func() *config.Config { return baseCfg }, approval, sessionStore, paths, opts, debugRaw)
}

func newServeJobsExecutorWithConfig(cfgSource func() *config.Config, approval runapproval.ResolvedMode, sessionStore runtime.SessionStoreOverrides, paths appmemory.Paths, opts Options, debugRaw bool) servejobs.LLMExecutor {
	return func(ctx context.Context, cfg servejobs.LLMConfig, onEvent func(core.Event)) (servejobs.LLMExecResult, error) {
		var search *bool
		if cfg.Search {
			v := true
			search = &v
		}

		var progressive *runpkg.ProgressiveOptions
		if cfg.Progressive {
			progressive = &runpkg.ProgressiveOptions{
				StopWhen:     cfg.StopWhen,
				ContinueWith: cfg.ContinueWith,
			}
		}

		runner := NewCmdRunner(cfgSource(), ServeJobsRunnerOptions(opts, debugRaw, approval, sessionStore, paths))

		result, err := runner.Run(ctx, runpkg.Request{
			Platform:        runpkg.PlatformJob,
			AgentName:       cfg.AgentName,
			ModelPolicy:     policyOrEmpty(cfg.ModelPolicy),
			ParentModel:     parentModelOrEmpty(cfg.ParentModel),
			Prompt:          cfg.Instructions,
			SessionID:       cfg.SessionID,
			SessionName:     cfg.SessionName,
			Persist:         cfg.SessionPersistenceEnabled(),
			Provider:        cfg.Provider,
			Model:           cfg.Model,
			Cwd:             cfg.Cwd,
			Tools:           cfg.Tools,
			ReadDirs:        append([]string(nil), cfg.ReadDir...),
			WriteDirs:       append([]string(nil), cfg.WriteDir...),
			MaxTurns:        cfg.MaxTurns,
			MaxOutputTokens: cfg.MaxOutputTokens,
			Search:          search,
			SystemMessage:   cfg.SystemMessage,
			Skills:          cfg.Skills,
			Progressive:     progressive,
		}, eventSinkFunc(onEvent))
		return servejobs.LLMExecResult{Progressive: progressiveFromRunResult(result.Progressive)}, err
	}
}

func policyOrEmpty(p *modelpolicy.Policy) modelpolicy.Policy {
	if p != nil {
		return *p
	}
	return modelpolicy.Policy{}
}

func parentModelOrEmpty(p *runpkg.ParentModel) runpkg.ParentModel {
	if p != nil {
		return *p
	}
	return runpkg.ParentModel{}
}
