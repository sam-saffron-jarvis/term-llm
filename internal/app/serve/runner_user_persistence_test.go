package serve

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
)

// rejectUserMessageRows makes every later user-row insert into the session
// database at path fail, as a full disk or a lost lock would.
func rejectUserMessageRows(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	must.NoErr(t, err)
	defer db.Close()
	must.NoErr(t, must.ErrOf(db.Exec(`CREATE TRIGGER reject_user_rows BEFORE INSERT ON messages WHEN NEW.role = 'user' BEGIN SELECT RAISE(ABORT,'injected user row failure'); END`)))
}

// A run whose user message was never stored must not reach the model: the
// answer would belong to a turn that disappears on restart. Collaborative and
// rush runs already refuse with errServeSessionPersistence; ordinary
// single-turn and progressive runs do not.
func TestRunStopsWhenUserMessageIsNotPersisted(t *testing.T) {
	for _, tc := range []struct {
		name        string
		progressive *runpkg.ProgressiveOptions
	}{
		{name: "single_turn"},
		{name: "progressive", progressive: &runpkg.ProgressiveOptions{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			path := filepath.Join(t.TempDir(), "sessions.db")
			cfg := &config.Config{DefaultProvider: "mock", Providers: map[string]config.ProviderConfig{"mock": {Model: "mock-model"}}, Sessions: config.SessionsConfig{Enabled: true, Path: path}}
			store := sessiontest.Open(t, path)
			rejectUserMessageRows(t, path)

			provider := mockprovider.NewMockProvider("mock").AddTextResponse("an answer for a lost turn")
			runner := newCmdRunner(cfg, cmdRunnerOptions{Store: store}).(*cmdRunner)
			const sessionID = "lost-user-row"
			ctx := core.ContextWithSessionID(context.Background(), sessionID)
			_, runErr := runner.Run(ctx, runpkg.Request{
				Platform:         runpkg.PlatformConsole,
				SessionID:        sessionID,
				ProviderInstance: provider,
				Cwd:              t.TempDir(),
				Messages:         []core.Message{core.UserText("please answer")},
				Progressive:      tc.progressive,
			}, nil)

			if requests := provider.RecordedRequests(); len(requests) != 0 {
				t.Errorf("provider received %d requests for a turn whose user message was not stored", len(requests))
			}
			if runErr == nil {
				t.Error("run reported success although its user message was not stored")
			}
			stored, err := store.Get(context.Background(), sessionID)
			must.NoErr(t, err)
			if stored.UserTurns != 0 {
				t.Errorf("user turns = %d, want 0 for an unstored user message", stored.UserTurns)
			}
			if stored.Status != session.StatusError {
				t.Errorf("session status = %q, want %q after a refused run", stored.Status, session.StatusError)
			}
		})
	}
}

// A run with no new input, such as a resumed suspended response, still commits
// its unsaved history before dispatch. A failed snapshot must refuse the run
// even though there are no new opening messages to count.
func TestPersistInitialReportsFailedHistorySnapshotWithoutNewInput(t *testing.T) {
	store := newServeRuntimeTestStore()
	must.NoErr(t, store.Create(context.Background(), &session.Session{ID: "sess-resume"}))
	store.replaceFailures[1] = errors.New("snapshot failed")
	rt := &serveRuntime{store: store}
	history := []core.Message{core.UserText("earlier"), core.AssistantText("answer")}
	persistence := newServeRunPersistence(rt, "sess-resume", 1, serveRunSpec{stateful: true, persisted: true}, history, nil, false, "")

	if persistence.persistInitial(context.Background(), false) {
		t.Fatal("persistInitial reported a failed history snapshot as durable")
	}
	if !persistence.persistInitial(context.Background(), false) {
		t.Fatal("persistInitial reported a committed history snapshot as failed")
	}
}

// A turn opening with several rows commits all of them or none: a refused turn
// must not leave a prefix of its input in the transcript for a retry to repeat.
func TestServeTurnOpeningCommitsAllOrNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	store := sessiontest.Open(t, path)
	provider := mockprovider.NewMockProvider("mock").AddTextResponse("first answer").AddTextResponse("lost answer")
	rt := &serveRuntime{provider: provider, providerKey: "mock", engine: engine.NewEngine(provider, nil), store: store, defaultModel: "mock-model"}
	ctx := context.Background()
	const sessionID = "sess-atomic-opening"
	must.NoErr(t, must.ErrOf(rt.Run(ctx, true, false, []core.Message{core.UserText("hello")}, core.Request{SessionID: sessionID})))
	db, err := sql.Open("sqlite", path)
	must.NoErr(t, err)
	defer db.Close()
	must.NoErr(t, must.ErrOf(db.Exec(`CREATE TRIGGER reject_second_half BEFORE INSERT ON messages WHEN NEW.text_content = 'second half' BEGIN SELECT RAISE(ABORT,'injected row failure'); END`)))

	_, err = rt.Run(ctx, true, false, []core.Message{core.UserText("first half"), core.UserText("second half")}, core.Request{SessionID: sessionID})
	if !errors.Is(err, errServeSessionPersistence) {
		t.Fatalf("Run() error = %v, want %v", err, errServeSessionPersistence)
	}
	if requests := provider.RecordedRequests(); len(requests) != 1 {
		t.Fatalf("provider requests = %d, want only the first turn's", len(requests))
	}
	messages, err := store.GetMessages(ctx, sessionID, 0, 0)
	must.NoErr(t, err)
	for _, message := range messages {
		if message.TextContent == "first half" {
			t.Fatal("refused turn left the first row of its opening in the transcript")
		}
	}
}
