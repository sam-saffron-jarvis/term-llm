package cmd

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	appmemory "github.com/term-llm/term-llm/internal/app/memory"
	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	appserve "github.com/term-llm/term-llm/internal/app/serve"
	servejobs "github.com/term-llm/term-llm/internal/app/serve/jobs"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/modelpolicy"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestJobsExecutorParentSelectionAndPolicyPersistence(t *testing.T) {
	old := serveFlags.Provider
	serveFlags.Provider = "other"
	t.Cleanup(func() { serveFlags.Provider = old })
	cfg := &config.Config{DefaultProvider: "other", Providers: map[string]config.ProviderConfig{"other": {Model: "wrong"}, "debug": {Model: "allowed"}}, Sessions: config.SessionsConfig{Enabled: true, Path: filepath.Join(t.TempDir(), "jobs.db")}}
	policy := modelpolicy.Policy{}.With("boss", []string{"debug:allowed"})
	parent := runpkg.ParentModel{Provider: "debug", Model: "allowed"}
	executor := appserve.NewServeJobsExecutor(cfg, resolvedApprovalMode{Mode: tools.ModePrompt}, appruntime.SessionStoreOverrides{}, appmemory.Paths{}, serveRuntimeFixtureOptions(), false)
	id := session.NewID()
	// Keep the real debug provider/model selection, but not its full demo response.
	request := servejobs.LLMConfig{Instructions: "markdown*30,markdown*10", Cwd: t.TempDir(), ParentModel: &parent, ModelPolicy: &policy, SessionID: id}
	must.NoErr(t, must.ErrOf(executor(context.Background(), request, nil)), "parent selection was overridden by serve flag")
	store := sessiontest.Open(t, cfg.Sessions.Path)
	saved, err := store.Get(context.Background(), id)
	if err != nil || saved == nil || saved.ProviderKey != "debug" || saved.Model != "allowed" || len(saved.ModelPolicy.Rules) != 1 {
		t.Fatalf("job session = %+v, %v", saved, err)
	}
	request.SessionID = session.NewID()
	request.Model = "other:wrong"
	if _, err := executor(context.Background(), request, nil); err == nil || !strings.Contains(err.Error(), "boss") {
		t.Fatalf("denied job = %v", err)
	}
	denied, err := store.Get(context.Background(), request.SessionID)
	if err != nil && err != session.ErrNotFound {
		t.Fatal(err)
	}
	if denied != nil {
		t.Fatalf("denied job created a session: %+v", denied)
	}
}
