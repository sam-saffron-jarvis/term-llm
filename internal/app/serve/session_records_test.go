package serve

import (
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
)

// A session's next runtime, such as after a restart, must know what the last
// one sent, or the provider's cache is lost.
func TestRunnerKeepsSessionRecords(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	store := sessiontest.New(t)
	sess := &session.Session{ID: session.NewID(), Provider: "mock", ProviderKey: "mock", Model: "mock-model", CWD: t.TempDir()}
	must.NoErr(t, store.Create(t.Context(), sess))
	cfg := &config.Config{DefaultProvider: "mock", Providers: map[string]config.ProviderConfig{"mock": {Model: "mock-model"}}}
	prepare := func() *PreparedRun {
		t.Helper()
		env, err := NewRunner(cfg, RunnerOptions{Store: store}).Prepare(t.Context(), runpkg.Request{
			Platform: runpkg.PlatformWeb, SessionID: sess.ID, Cwd: sess.CWD, DeferSession: true,
			ProviderInstance: mockprovider.NewMockProvider("mock"),
		}, nil)
		must.NoErr(t, err)
		t.Cleanup(env.Close)
		return env
	}
	prepare().Engine().SessionRecords().Save(sess.ID, "probe", "kept")
	var got string
	if !prepare().Engine().SessionRecords().Load(sess.ID, "probe", &got) || got != "kept" {
		t.Fatalf("the next runtime loaded %q, want what the last one saved", got)
	}
}
