package serve

import (
	"context"
	"encoding/json"
	"io"

	appmemory "github.com/term-llm/term-llm/internal/app/memory"
	"github.com/term-llm/term-llm/internal/app/runtime"
	runapproval "github.com/term-llm/term-llm/internal/app/runtime/approval"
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
