package serve

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appmemory "github.com/term-llm/term-llm/internal/app/memory"
	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	runapproval "github.com/term-llm/term-llm/internal/app/runtime/approval"
	servejobs "github.com/term-llm/term-llm/internal/app/serve/jobs"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

func resolveJobSettingsForTest(baseCfg *config.Config, cfg servejobs.LLMConfig, opts Options, paths appmemory.Paths) (SessionSettings, string, error) {
	var search *bool
	if cfg.Search {
		v := true
		search = &v
	}
	req := runpkg.Request{
		Platform:        runpkg.PlatformJob,
		AgentName:       cfg.AgentName,
		Prompt:          cfg.Instructions,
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
	}
	runner := newCmdRunner(baseCfg, ServeJobsRunnerOptions(opts, false, runapproval.ResolvedMode{}, appruntime.SessionStoreOverrides{}, paths)).(*cmdRunner)
	providerFlag := strings.TrimSpace(req.Provider)
	if providerFlag == "" {
		providerFlag = strings.TrimSpace(runner.defaults.Provider)
	}
	settings, err := runner.resolveSettings(baseCfg, nil, req, providerFlag)
	if err != nil {
		return SessionSettings{}, "", err
	}
	userPrompt := ""
	if msgs := requestInputMessages(req); len(msgs) > 0 {
		userPrompt = core.MessageText(msgs[0])
	}
	return settings, userPrompt, nil
}

func sliceHasString(items []string, want string) bool {
	for _, it := range items {
		if it == want {
			return true
		}
	}
	return false
}

// TestApplyJobLLMProviderModel covers provider/model override correctness
// (including the provider:model form and serve-flag fallback) AND asserts the
// shared base config is never mutated (deep-copy isolation, as spawn_runner does).
func TestApplyJobLLMProviderModel(t *testing.T) {
	newBase := func() *config.Config {
		return &config.Config{
			DefaultProvider: "openai",
			Providers: map[string]config.ProviderConfig{
				"openai":     {Type: config.ProviderTypeOpenAI, Model: "gpt-x"},
				"claude-bin": {Type: config.ProviderTypeAnthropic, Model: "opus"},
			},
		}
	}

	cases := []struct {
		name          string
		cfg           servejobs.LLMConfig
		serveProvider string
		wantProvider  string
		wantModel     string
	}{
		{
			name:         "provider:model form",
			cfg:          servejobs.LLMConfig{Provider: "claude-bin:opus-max"},
			wantProvider: "claude-bin",
			wantModel:    "opus-max",
		},
		{
			name:         "provider only keeps its configured model",
			cfg:          servejobs.LLMConfig{Provider: "claude-bin"},
			wantProvider: "claude-bin",
			wantModel:    "opus",
		},
		{
			name:         "model only overrides the active provider's model",
			cfg:          servejobs.LLMConfig{Model: "gpt-y"},
			wantProvider: "openai",
			wantModel:    "gpt-y",
		},
		{
			name:         "provider and model combine (model wins as most specific)",
			cfg:          servejobs.LLMConfig{Provider: "claude-bin", Model: "sonnet"},
			wantProvider: "claude-bin",
			wantModel:    "sonnet",
		},
		{
			name:          "omitted provider falls back to the serve-level flag",
			cfg:           servejobs.LLMConfig{},
			serveProvider: "claude-bin:opus-max",
			wantProvider:  "claude-bin",
			wantModel:     "opus-max",
		},
		{
			name:         "no overrides preserves the base default",
			cfg:          servejobs.LLMConfig{},
			wantProvider: "openai",
			wantModel:    "gpt-x",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := newBase()
			runner := newCmdRunner(base, ServeJobsRunnerOptions(Options{Provider: tc.serveProvider}, false, runapproval.ResolvedMode{}, appruntime.SessionStoreOverrides{}, appmemory.Paths{})).(*cmdRunner)

			jobCfg, _, selected, _, err := runner.resolveRunModel(context.Background(), runpkg.Request{
				Platform: runpkg.PlatformJob,
				Provider: tc.cfg.Provider,
				Model:    tc.cfg.Model,
			})
			must.NoErr(t, err, "resolveRunModel")

			if jobCfg.DefaultProvider != tc.wantProvider || selected.Provider != tc.wantProvider {
				t.Errorf("DefaultProvider = %q (selected %q), want %q", jobCfg.DefaultProvider, selected.Provider, tc.wantProvider)
			}
			if got := jobCfg.Providers[tc.wantProvider].Model; got != tc.wantModel || selected.Model != tc.wantModel {
				t.Errorf("active model = %q (selected %q), want %q", got, selected.Model, tc.wantModel)
			}

			// Deep-copy isolation: the shared base config must be untouched.
			if base.DefaultProvider != "openai" {
				t.Errorf("base DefaultProvider mutated to %q", base.DefaultProvider)
			}
			if base.Providers["openai"].Model != "gpt-x" {
				t.Errorf("base openai model mutated to %q", base.Providers["openai"].Model)
			}
			if base.Providers["claude-bin"].Model != "opus" {
				t.Errorf("base claude-bin model mutated to %q", base.Providers["claude-bin"].Model)
			}
		})
	}
}

// TestResolveJobLLMSettingsThreadsAskOptions verifies the parity options reach the
// resolved settings / user prompt, and that omitted options fall back to the
// serve-level defaults (backward compatibility).
func TestResolveJobLLMSettingsThreadsAskOptions(t *testing.T) {
	cases := []struct {
		name   string
		cfg    servejobs.LLMConfig
		opts   Options
		verify func(t *testing.T, s SessionSettings, userPrompt string)
	}{
		{
			name: "max_turns overrides the default",
			cfg:  servejobs.LLMConfig{Instructions: "hi", MaxTurns: 400},
			verify: func(t *testing.T, s SessionSettings, _ string) {
				if s.MaxTurns != 400 {
					t.Errorf("MaxTurns = %d, want 400", s.MaxTurns)
				}
			},
		},
		{
			name: "max_turns omitted falls back to default 50",
			cfg:  servejobs.LLMConfig{Instructions: "hi"},
			verify: func(t *testing.T, s SessionSettings, _ string) {
				if s.MaxTurns != 50 {
					t.Errorf("MaxTurns = %d, want default 50", s.MaxTurns)
				}
			},
		},
		{
			name: "max_output_tokens reaches settings",
			cfg:  servejobs.LLMConfig{Instructions: "hi", MaxOutputTokens: 8192},
			verify: func(t *testing.T, s SessionSettings, _ string) {
				if s.MaxOutputTokens != 8192 {
					t.Errorf("MaxOutputTokens = %d, want 8192", s.MaxOutputTokens)
				}
			},
		},
		{
			name: "tools override",
			cfg:  servejobs.LLMConfig{Instructions: "hi", Tools: "shell,read_file"},
			verify: func(t *testing.T, s SessionSettings, _ string) {
				if s.Tools != "shell,read_file" {
					t.Errorf("Tools = %q, want %q", s.Tools, "shell,read_file")
				}
			},
		},
		{
			name: "tools omitted falls back to serve default",
			cfg:  servejobs.LLMConfig{Instructions: "hi"},
			opts: Options{Tools: "glob"},
			verify: func(t *testing.T, s SessionSettings, _ string) {
				if s.Tools != "glob" {
					t.Errorf("Tools = %q, want serve default %q", s.Tools, "glob")
				}
			},
		},
		{
			name: "search enabled by the job",
			cfg:  servejobs.LLMConfig{Instructions: "hi", Search: true},
			verify: func(t *testing.T, s SessionSettings, _ string) {
				if !s.Search {
					t.Error("Search = false, want true")
				}
			},
		},
		{
			name: "search inherited from serve default",
			cfg:  servejobs.LLMConfig{Instructions: "hi"},
			opts: Options{Search: true},
			verify: func(t *testing.T, s SessionSettings, _ string) {
				if !s.Search {
					t.Error("Search = false, want true (serve default)")
				}
			},
		},
		{
			name: "read_dir and write_dir extend the serve dirs",
			cfg:  servejobs.LLMConfig{Instructions: "hi", ReadDir: []string{"/job/read"}, WriteDir: []string{"/job/write"}},
			opts: Options{ReadDirs: []string{"/serve/read"}, WriteDirs: []string{"/serve/write"}},
			verify: func(t *testing.T, s SessionSettings, _ string) {
				if !sliceHasString(s.ReadDirs, "/job/read") || !sliceHasString(s.ReadDirs, "/serve/read") {
					t.Errorf("ReadDirs = %v, want both serve and job read dirs", s.ReadDirs)
				}
				if !sliceHasString(s.WriteDirs, "/job/write") || !sliceHasString(s.WriteDirs, "/serve/write") {
					t.Errorf("WriteDirs = %v, want both serve and job write dirs", s.WriteDirs)
				}
			},
		},
		{
			name: "system_message override reaches the system prompt",
			cfg:  servejobs.LLMConfig{Instructions: "hi", SystemMessage: "CUSTOM-SYS"},
			verify: func(t *testing.T, s SessionSettings, _ string) {
				if !strings.Contains(s.SystemPrompt, "CUSTOM-SYS") {
					t.Errorf("SystemPrompt = %q, want it to contain the custom system message", s.SystemPrompt)
				}
			},
		},
		{
			name: "instructions become the user prompt verbatim",
			cfg:  servejobs.LLMConfig{Instructions: "summarize"},
			verify: func(t *testing.T, _ SessionSettings, userPrompt string) {
				if userPrompt != "summarize" {
					t.Errorf("userPrompt = %q, want the instructions verbatim", userPrompt)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			settings, userPrompt, err := resolveJobSettingsForTest(&config.Config{}, tc.cfg, tc.opts, appmemory.Paths{})
			must.NoErr(t, err, "resolveJobSettingsForTest")
			tc.verify(t, settings, userPrompt)
		})
	}
}

// TestJobsV2LLMSkillsFlagThreaded verifies the job's `skills` field is honored as
// the skills selector with precedence over the agent's skills — the contract the
// serve-jobs executor relies on when it passes cfg.Skills to SetupSkills (instead
// of the hard-coded "" used before this change). The disable path is fully
// deterministic, so a nil result proves the job value flowed through: were
// cfg.Skills ignored, the agent's "all" would have enabled skills.
func TestJobsV2LLMSkillsFlagThreaded(t *testing.T) {
	cases := []struct {
		name        string
		jobSkills   string
		agentSkills string
		cfg         config.SkillsConfig
		wantNil     bool
	}{
		{
			name:        "job none overrides agent all",
			jobSkills:   "none",
			agentSkills: "all",
			cfg:         config.SkillsConfig{Enabled: true},
			wantNil:     true,
		},
		{
			name:        "empty job falls back to agent none",
			jobSkills:   "",
			agentSkills: "none",
			cfg:         config.SkillsConfig{Enabled: true},
			wantNil:     true,
		},
		{
			name:      "empty job and agent uses config default (disabled)",
			jobSkills: "",
			cfg:       config.SkillsConfig{Enabled: false},
			wantNil:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			setup := SetupSkills(&cfg, tc.jobSkills, tc.agentSkills, io.Discard)
			if tc.wantNil && setup != nil {
				t.Fatalf("expected nil skills setup (job=%q agent=%q), got non-nil", tc.jobSkills, tc.agentSkills)
			}
		})
	}
}

func TestResolveJobLLMSettingsWithoutCwdDoesNotBindDaemonWorkspace(t *testing.T) {
	settings, _, err := resolveJobSettingsForTest(&config.Config{}, servejobs.LLMConfig{
		Instructions: "do work",
	}, Options{}, appmemory.Paths{})
	must.NoErr(t, err, "resolveJobSettingsForTest")
	if settings.PrimaryWorkspace != "" {
		t.Fatalf("PrimaryWorkspace = %q without explicit job cwd", settings.PrimaryWorkspace)
	}
}

// TestResolveJobLLMSettingsCwdRoutesToolRootsWithoutChdir asserts that cwd is
// routed into the explicit primary capability and shell working dir without
// mutating static allowlists or performing a process-wide os.Chdir.
func TestResolveJobLLMSettingsCwdRoutesToolRootsWithoutChdir(t *testing.T) {
	runCwd := t.TempDir()

	wd0, err := os.Getwd()
	must.NoErr(t, err, "getwd")

	settings, _, err := resolveJobSettingsForTest(&config.Config{}, servejobs.LLMConfig{
		Instructions: "do work",
		Cwd:          runCwd,
	}, Options{}, appmemory.Paths{})
	must.NoErr(t, err, "resolveJobSettingsForTest")

	if settings.ShellWorkingDir != runCwd {
		t.Errorf("ShellWorkingDir = %q, want cwd %q", settings.ShellWorkingDir, runCwd)
	}
	if settings.PrimaryWorkspace != runCwd {
		t.Errorf("PrimaryWorkspace = %q, want cwd %q", settings.PrimaryWorkspace, runCwd)
	}
	if len(settings.ReadDirs) != 0 || len(settings.WriteDirs) != 0 {
		t.Errorf("ReadDirs/WriteDirs = %v/%v, primary must remain separate from static allowlists", settings.ReadDirs, settings.WriteDirs)
	}

	wd1, err := os.Getwd()
	must.NoErr(t, err, "getwd")
	if wd0 != wd1 {
		t.Fatalf("process working dir changed (os.Chdir leaked): %q -> %q", wd0, wd1)
	}
}

// TestJobsV2LLMJobCwdRootsShellExecutionWithoutChdir is the focused integration
// test from the design: a program-equivalent task expressed as a native `llm`
// job with cwd set produces output rooted in that dir — and the run does not
// mutate the process working directory (no os.Chdir).
//
// It drives the real serve-jobs executor with the hermetic debug provider and a
// temp agent that enables the shell tool. The debug provider turns the
// instruction "shell touch <file>" into a shell tool call with no working_dir, so
// the file is created only if the shell tool is rooted at cwd via exec.Cmd.Dir.
func TestJobsV2LLMJobCwdRootsShellExecutionWithoutChdir(t *testing.T) {
	agentDir := t.TempDir()
	must.NoErr(t, os.WriteFile(filepath.Join(agentDir, "agent.yaml"),
		[]byte("name: cwd-probe\ndescription: probe shell cwd\ntools:\n  enabled: [shell]\n"), 0o644), "write agent.yaml")

	runCwd := t.TempDir()
	const sentinel = "rooted_here.txt"

	// Explicit resolved yolo keeps the test non-interactive without relying on
	// mutable serve command globals.
	wd0, err := os.Getwd()
	must.NoErr(t, err, "getwd")

	persist := false
	executor := NewServeJobsExecutor(&config.Config{}, runapproval.ResolvedMode{Mode: tools.ModeYolo, Source: runapproval.ModeSourceCLI}, appruntime.SessionStoreOverrides{}, appmemory.Paths{}, serveRuntimeFixtureOptions(), false)
	must.NoErr(t, must.ErrOf(executor(context.Background(), servejobs.LLMConfig{
		AgentName:      agentDir, // contains a path separator → loaded from disk
		Instructions:   "shell touch " + sentinel,
		Provider:       "debug",
		Cwd:            runCwd,
		PersistSession: &persist,
	}, nil)), "executor returned error")

	wd1, err := os.Getwd()
	must.NoErr(t, err, "getwd")
	if wd0 != wd1 {
		t.Fatalf("process working dir changed across run (os.Chdir leaked): %q -> %q", wd0, wd1)
	}

	if _, err := os.Stat(filepath.Join(runCwd, sentinel)); err != nil {
		t.Fatalf("expected shell rooted in cwd %q to create %q: %v", runCwd, sentinel, err)
	}
}
