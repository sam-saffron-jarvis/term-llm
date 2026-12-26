package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	memorydb "github.com/term-llm/term-llm/internal/memory"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type recentFixture struct {
	t        *testing.T
	env      Env
	agent    string
	path     string
	dbPath   string
	store    *memorydb.Store
	sessions session.Store
	provider *mockprovider.MockProvider
	wrapped  core.Provider // set to intercept Stream
}

func newRecentFixture(t *testing.T) *recentFixture {
	t.Helper()
	provider := mockprovider.NewMockProvider("recent")
	opts, sessions := nativeMineFixture(t, provider)
	f := &recentFixture{t: t, env: opts.Env, sessions: sessions, provider: provider, dbPath: opts.DBPath, wrapped: provider}
	f.agent = filepath.Join(t.TempDir(), "agent")
	f.path = filepath.Join(f.agent, "memory", "recent.md")
	must.NoErr(t, os.MkdirAll(filepath.Dir(f.path), 0o700))
	must.NoErr(t, os.WriteFile(filepath.Join(f.agent, "agent.yaml"), []byte("name: fixture\ndescription: fixture\n"), 0o600))
	f.env.Agent = f.agent
	f.env.NewEngine = func(core.Provider, *config.Config) *engine.Engine { return engine.NewEngine(f.wrapped, nil) }
	store, err := f.env.OpenStore()
	must.NoErr(t, err)
	t.Cleanup(func() { store.Close() })
	f.store = store
	return f
}

func (f *recentFixture) must(err error) {
	f.t.Helper()
	must.NoErr(f.t, err)
}

func (f *recentFixture) write(content string) {
	f.t.Helper()
	f.must(os.WriteFile(f.path, []byte(content), 0o600))
}

func (f *recentFixture) read() string {
	f.t.Helper()
	data, err := os.ReadFile(f.path)
	f.must(err)
	return string(data)
}

func (f *recentFixture) has(want ...string) {
	f.t.Helper()
	content := f.read()
	for _, text := range want {
		if !strings.Contains(content, text) {
			f.t.Fatalf("recent.md lacks %q:\n%s", text, content)
		}
	}
}

func (f *recentFixture) lacks(unwanted ...string) {
	f.t.Helper()
	content := f.read()
	for _, text := range unwanted {
		if strings.Contains(content, text) {
			f.t.Fatalf("recent.md still has %q:\n%s", text, content)
		}
	}
}

func (f *recentFixture) meta(key string) string {
	f.t.Helper()
	value, err := f.store.GetMeta(context.Background(), key)
	f.must(err)
	return value
}

func (f *recentFixture) session(id string, messages ...session.Message) {
	f.t.Helper()
	ctx := context.Background()
	f.must(f.sessions.Create(ctx, &session.Session{ID: id, Agent: f.agent, Status: session.StatusComplete, CreatedAt: time.Now(), UpdatedAt: time.Now()}))
	f.say(id, messages...)
}

func (f *recentFixture) say(id string, messages ...session.Message) {
	f.t.Helper()
	for _, msg := range messages {
		stored := session.NewMessage(id, core.UserText(msg.TextContent), -1)
		stored.CreatedAt = msg.CreatedAt
		f.must(f.sessions.AddMessage(context.Background(), id, stored))
	}
}

// updatedAt backdates a session past the checkpoint's whole-second slack.
func (f *recentFixture) updatedAt(id string, at time.Time) {
	f.t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(f.dbPath), "sessions.db"))
	f.must(err)
	defer db.Close()
	_, err = db.Exec(`UPDATE sessions SET updated_at = ? WHERE id = ?`, at, id)
	f.must(err)
}

func said(text string, ago time.Duration) session.Message {
	return session.Message{TextContent: text, CreatedAt: time.Now().Add(-ago)}
}

func (f *recentFixture) fragment(path, content, source string, at time.Time) {
	f.t.Helper()
	f.must(f.store.CreateFragment(context.Background(), &memorydb.Fragment{Agent: f.agent, Path: path, Content: content, Source: source, CreatedAt: at, UpdatedAt: at}))
}

func (f *recentFixture) reply(edits ...any) {
	if edits == nil {
		edits = []any{}
	}
	f.provider.AddToolCall("edits", editRecentToolName, map[string]any{"edits": edits})
}

func (f *recentFixture) update() error {
	return UpdateRecent(UpdateRecentOptions{Env: f.env, MaxInputChars: DefaultUpdateRecentMaxInputChars, TargetTokens: DefaultUpdateRecentTargetTokens, FragmentChars: DefaultUpdateRecentFragmentChars})
}

func (f *recentFixture) promote() error {
	return Promote(PromoteOptions{Env: f.env, RecentMaxBytes: DefaultRecentMaxBytes})
}

func (f *recentFixture) calls(want int) {
	f.t.Helper()
	if got := len(f.provider.RecordedRequests()); got != want {
		f.t.Fatalf("provider calls = %d, want %d", got, want)
	}
}

func (f *recentFixture) prompt() string {
	requests := f.provider.RecordedRequests()
	return core.MessageText(requests[len(requests)-1].Messages[1])
}

// exec runs raw SQL, letting tests fail a commit where a crash would land.
func (f *recentFixture) exec(query string) {
	f.t.Helper()
	db, err := sql.Open("sqlite", f.dbPath)
	f.must(err)
	defer db.Close()
	_, err = db.Exec(query)
	f.must(err)
}

func day(ago time.Duration) string { return time.Now().Add(-ago).UTC().Format(recentDay) }

const keptRule = "- Never delete this unrelated rule [2026-01-02]\n"

func managedRecent(active ...string) string {
	content := "## Current state (2026-01-02 00:00Z)\n\n### Rules and preferences\n\n" + keptRule
	if len(active) > 0 {
		content += "\n### Active work\n\n" + strings.Join(active, "\n") + "\n"
	}
	return content
}

func TestRecentWritersEditItemsAndKeepTheRest(t *testing.T) {
	for _, writer := range []string{"update-recent", "promote", "consolidate"} {
		t.Run(writer, func(t *testing.T) {
			f := newRecentFixture(t)
			// A date-only item can be as recent as the end of its UTC day.
			evidence := time.Now().UTC().Add(-26 * time.Hour)
			oldDay := evidence.AddDate(0, 0, -1).Format(recentDay)
			f.write(managedRecent("- Old plan [" + oldDay + "]"))
			f.reply(replaceRecent(2, "New plan", 1))
			var err error
			switch writer {
			case "update-recent":
				f.session("s", session.Message{TextContent: "The plan changed", CreatedAt: evidence})
				err = f.update()
			case "promote":
				f.fragment("fragments/plan.md", "The plan changed", "manual", evidence)
				err = f.promote()
			case "consolidate":
				f.fragment("fragments/plan.md", "The plan changed", "manual", evidence)
				opts := ConsolidateOptions{Env: f.env, RecentMaxBytes: DefaultRecentMaxBytes, HalfLife: 30}
				before := f.read()
				f.must(Consolidate(opts))
				if f.read() != before || f.meta(memoryPromoteMetaKey(f.agent)) != "" {
					t.Fatal("preview wrote something")
				}
				f.reply(replaceRecent(2, "New plan", 1))
				opts.Apply = true
				err = Consolidate(opts)
			}
			f.must(err)
			// Dated by the evidence, not by this run.
			f.has(keptRule, "- New plan ["+evidence.Format(recentDay)+"]\n")
			f.lacks("Old plan")
			if !strings.Contains(f.prompt(), "The plan changed") {
				t.Fatal("evidence missing from the prompt")
			}
			tools := f.provider.RecordedRequests()[0].Tools
			if len(tools) != 1 || tools[0].Name != editRecentToolName {
				t.Fatalf("tools = %+v", tools)
			}
			calls := len(f.provider.RecordedRequests())
			if writer == "update-recent" {
				f.must(f.update())
			} else {
				f.must(f.promote())
			}
			f.calls(calls)
		})
	}
}

func TestRecentBadResponsesChangeNothing(t *testing.T) {
	call := func(id, args string) core.ToolCall {
		return core.ToolCall{ID: id, Name: editRecentToolName, Arguments: []byte(args)}
	}
	for name, turn := range map[string]mockprovider.MockTurn{
		"no call":        {Text: "## Current state\n\nrewritten"},
		"no edits field": {ToolCalls: []core.ToolCall{call("a", `{}`)}},
		"null edits":     {ToolCalls: []core.ToolCall{call("a", `{"edits":null}`)}},
		"misplaced add":  {ToolCalls: []core.ToolCall{call("a", `{"edits":[],"add":[{"text":"lost"}]}`)}},
		"repeated edits": {ToolCalls: []core.ToolCall{call("a", `{"edits":[{"op":"confirm","id":1,"source":1}],"edits":[]}`)}},
		"wrong case":     {ToolCalls: []core.ToolCall{call("a", `{"Edits":[]}`)}},
		"bad JSON":       {ToolCalls: []core.ToolCall{call("a", `{"edits":[`)}},
		"two calls":      {ToolCalls: []core.ToolCall{call("a", `{"edits":[]}`), call("b", `{"edits":[]}`)}},
		"good and bad":   {ToolCalls: []core.ToolCall{call("a", `{"edits":[]}`), call("b", `{"edits":[`)}},
		"other tool":     {ToolCalls: []core.ToolCall{call("a", `{"edits":[]}`), {ID: "b", Name: "shell", Arguments: []byte(`{}`)}}},
		"provider error": {Error: errors.New("HTTP 500 " + nativeSyntheticSecret)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRecentFixture(t)
			f.write(managedRecent())
			f.session("s", said("new activity", time.Hour))
			f.provider.AddTurn(turn)
			before := f.read()
			if err := f.update(); err == nil || strings.Contains(err.Error(), nativeSyntheticSecret) {
				t.Fatalf("error = %v", err)
			}
			if f.read() != before || f.meta(updateRecentOffsetMetaKey("s")) != "" || f.meta(memoryUpdateRecentMetaKey(f.agent)) != "" {
				t.Fatal("a failed response changed the file or a checkpoint")
			}
			f.calls(1)
			f.reply(addRecent("Active work", "Recovered", 1))
			f.must(f.update())
			f.has("Recovered", keptRule)
		})
	}
}

// brokenAfterCall delivers a complete tool call and then fails the stream.
type brokenAfterCall struct{ *mockprovider.MockProvider }

type brokenStream struct {
	core.Stream
	called bool
}

func (p brokenAfterCall) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	stream, err := p.MockProvider.Stream(ctx, req)
	return &brokenStream{Stream: stream}, err
}

func (s *brokenStream) Recv() (core.Event, error) {
	if s.called {
		return core.Event{}, errors.New("connection reset by peer")
	}
	event, err := s.Stream.Recv()
	s.called = event.Type == core.EventToolCall
	return event, err
}

func TestRecentCallFromBrokenStreamIsNotApplied(t *testing.T) {
	f := newRecentFixture(t)
	f.write(managedRecent())
	f.session("s", said("new activity", time.Hour))
	f.reply(addRecent("Active work", "Unconfirmed", 1))
	f.wrapped = brokenAfterCall{f.provider}
	if err := f.update(); err == nil {
		t.Fatal("accepted a call whose stream failed")
	}
	f.lacks("Unconfirmed")
	if f.meta(updateRecentOffsetMetaKey("s")) != "" {
		t.Fatal("offset advanced")
	}
}

func TestRecentInlineProviderCallAndFutureEvidence(t *testing.T) {
	f := newRecentFixture(t)
	f.provider.WithCapabilities(core.Capabilities{ToolCalls: true, InlineToolLoop: true})
	f.write(managedRecent())
	f.session("s", said("clock was wrong", -72*time.Hour))
	f.provider.AddTurn(mockprovider.MockTurn{InlineTools: true, InlineText: "Done.", ToolCalls: []core.ToolCall{{
		ID: "a", Name: editRecentToolName, Arguments: []byte(`{"edits":[{"op":"add","section":"Active work","text":"Inline","source":1}]}`),
	}}})
	f.must(f.update())
	f.has("- Inline [" + day(0) + "]")
}

func TestRecentRejectedEditsStillAdvanceCheckpoints(t *testing.T) {
	for name, edits := range map[string][]any{"empty": nil, "all rejected": {addRecent("Nowhere", "x", 1), addRecent("Active work", "api_key: "+nativeSyntheticSecret, 1)}} {
		t.Run(name, func(t *testing.T) {
			f := newRecentFixture(t)
			f.write(managedRecent())
			f.session("s", said("chatter", time.Hour))
			f.reply(edits...)
			before := f.read()
			f.must(f.update())
			if f.read() != before || f.meta(updateRecentOffsetMetaKey("s")) != "1" {
				t.Fatal("file changed or offset did not advance")
			}
			f.must(f.update())
			f.calls(1)
		})
	}
}

func TestRecentOversizedProposalsStayWithinBudget(t *testing.T) {
	f := newRecentFixture(t)
	f.fragment("fragments/fact.md", "Safe fact", "manual", time.Now().Add(-time.Hour))
	f.write(managedRecent())
	var edits []any
	for i := range 20 {
		edits = append(edits, addRecent("Active work", fmt.Sprintf("%d %s", i, strings.Repeat("界", 100)), 1))
	}
	f.reply(edits...)
	f.must(Promote(PromoteOptions{Env: f.env, RecentMaxBytes: 900}))
	f.has(keptRule, "界 [")
	if size := len(f.read()); size > 900 {
		t.Fatalf("%d bytes over a 900 byte cap", size)
	}
	if f.meta(memoryPromoteMetaKey(f.agent)) == "" {
		t.Fatal("watermark did not advance")
	}
	f.calls(1)
}

func TestRecentCrashAfterSwapFinishesWithoutRepeating(t *testing.T) {
	for _, byPromote := range []bool{false, true} {
		t.Run(fmt.Sprintf("by promote %v", byPromote), func(t *testing.T) {
			f := newRecentFixture(t)
			f.write(managedRecent())
			f.session("s", said("first fact", 2*time.Hour))
			f.reply(addRecent("Active work", "First", 1))
			// The intent row can be written but not cleared, as if the process died
			// between the rename and the final commit.
			f.exec(`CREATE TRIGGER crash BEFORE DELETE ON memory_meta WHEN old.key LIKE 'recent_pending_%' BEGIN SELECT RAISE(ABORT, 'crash'); END`)
			if err := f.update(); err == nil {
				t.Fatal("commit did not fail")
			}
			f.has("First", keptRule)
			if f.meta(updateRecentOffsetMetaKey("s")) != "" {
				t.Fatal("offset committed separately from the intent")
			}
			f.exec(`DROP TRIGGER crash`)

			// A dry run may not finish the commit, and must not repeat the evidence.
			f.env.DryRun = true
			f.must(f.update())
			f.calls(1)
			if f.meta(updateRecentOffsetMetaKey("s")) != "" {
				t.Fatal("dry run finished the commit")
			}
			f.env.DryRun = false
			if byPromote { // either writer finishes the other's commit
				f.must(f.promote())
				f.calls(1)
				if f.meta(updateRecentOffsetMetaKey("s")) != "1" {
					t.Fatal("promote did not finish the interrupted update")
				}
			}

			// New activity arrived meanwhile. Only that reaches the model.
			f.say("s", said("second fact", time.Hour))
			f.reply(addRecent("Active work", "Second", 1))
			f.must(f.update())
			f.calls(2)
			if strings.Contains(f.prompt(), "first fact") || !strings.Contains(f.prompt(), "second fact") {
				t.Fatal("recovery repeated consumed evidence or skipped new evidence")
			}
			f.has("First", "Second", keptRule)
		})
	}
}

func TestRecentCrashBeforeSwapAndLaterEditsDiscardTheIntent(t *testing.T) {
	for name, after := range map[string]string{"old file": "", "edited file": managedRecent("- Written by hand")} {
		t.Run(name, func(t *testing.T) {
			f := newRecentFixture(t)
			before := managedRecent()
			f.write(before)
			f.session("s", said("first fact", time.Hour))
			f.reply(addRecent("Active work", "First", 1))
			f.exec(`CREATE TRIGGER crash BEFORE DELETE ON memory_meta WHEN old.key LIKE 'recent_pending_%' BEGIN SELECT RAISE(ABORT, 'crash'); END`)
			if err := f.update(); err == nil {
				t.Fatal("commit did not fail")
			}
			f.exec(`DROP TRIGGER crash`)
			if after == "" {
				after = before
			}
			f.write(after)
			f.reply(addRecent("Active work", "First", 1))
			f.must(f.update())
			f.calls(2)
			f.has("First", keptRule)
			if strings.Contains(after, "by hand") {
				f.has("- Written by hand [" + day(0) + "]")
			}
		})
	}
}

// editsDuring changes the file while the model is answering.
type editsDuring struct {
	*mockprovider.MockProvider
	edit func()
}

func (p editsDuring) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	p.edit()
	return p.MockProvider.Stream(ctx, req)
}

func TestRecentConcurrentHandEditIsNotOverwritten(t *testing.T) {
	f := newRecentFixture(t)
	f.write(managedRecent())
	f.session("s", said("fact", time.Hour))
	f.reply(addRecent("Active work", "First", 1))
	f.wrapped = editsDuring{f.provider, func() { f.write(managedRecent("- Written by hand")) }}
	if err := f.update(); err == nil || !strings.Contains(err.Error(), "changed while") {
		t.Fatalf("error = %v", err)
	}
	f.has("Written by hand")
	f.lacks("First")
	if f.meta(updateRecentOffsetMetaKey("s")) != "" {
		t.Fatal("offset advanced")
	}
	f.wrapped = f.provider
	f.reply(addRecent("Active work", "First", 1))
	f.must(f.update())
	f.has("Written by hand", "First")
}

func TestRecentHandEditDuringEmptyAnswerKeepsCheckpoints(t *testing.T) {
	f := newRecentFixture(t)
	f.write(managedRecent())
	f.session("s", said("fact", time.Hour))
	f.reply()
	f.wrapped = editsDuring{f.provider, func() { f.write(managedRecent("- Written by hand")) }}
	if err := f.update(); err == nil || !strings.Contains(err.Error(), "changed while") {
		t.Fatalf("error = %v", err)
	}
	f.has("Written by hand")
	if f.meta(updateRecentOffsetMetaKey("s")) != "" || f.meta(memoryUpdateRecentMetaKey(f.agent)) != "" {
		t.Fatal("checkpoints advanced past an answer about a stale file")
	}
}

func TestRecentCurrentSessionIsReadOnceDeselected(t *testing.T) {
	ctx := context.Background()
	f := newRecentFixture(t)
	f.write(managedRecent())
	f.session("current", said("current fact", time.Hour))
	f.must(f.sessions.SetCurrent(ctx, "current"))
	f.updatedAt("current", time.Now().Add(-time.Hour))
	f.session("other", said("other fact", time.Hour))
	f.reply()
	f.must(f.update())
	if strings.Contains(f.prompt(), "current fact") {
		t.Fatal("current session was read")
	}
	f.must(f.update())
	f.calls(1)
	f.must(f.sessions.ClearCurrent(ctx))
	f.reply()
	f.must(f.update())
	if prompt := f.prompt(); !strings.Contains(prompt, "current fact") || strings.Contains(prompt, "other fact") {
		t.Fatal("deselected session was lost, or read messages repeated")
	}
}

func TestRecentWritesNeverWidenPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permissions")
	}
	for _, mode := range []os.FileMode{0, 0o600, 0o640, 0o400} {
		f := newRecentFixture(t)
		want := mode
		if mode == 0 {
			want = 0o600 // a new file is private
		} else {
			f.write(managedRecent())
			f.must(os.Chmod(f.path, mode))
		}
		f.session("s", said("fact", time.Hour))
		f.reply(addRecent("Active work", "Added", 1))
		f.must(f.update())
		f.has("Added")
		info, err := os.Stat(f.path)
		f.must(err)
		if got := info.Mode().Perm(); got != want {
			t.Errorf("mode %o became %o", mode, got)
		}
	}
}

func TestRecentIdleRunsExpireAndDateWithoutProvider(t *testing.T) {
	f := newRecentFixture(t)
	f.write(managedRecent("- Finished long ago ["+day(8*24*time.Hour)+"]", "- Added by hand", "- "+strings.Repeat("padding ", 20), "- password: hunter2hunter2"))
	f.must(Promote(PromoteOptions{Env: f.env, RecentMaxBytes: 200})) // idle runs never evict
	f.has(keptRule, "- Added by hand ["+day(0)+"]", "password: [redacted]")
	f.lacks("Finished long ago", "hunter2")
	settled := f.read()
	if len(settled) <= 200 {
		t.Fatal("fixture no longer exceeds the small cap")
	}
	for range 3 {
		f.must(f.promote())
		f.must(f.update())
	}
	if f.read() != settled {
		t.Fatal("idle runs keep rewriting the file")
	}
	f.calls(0)
}

func TestRecentSeededEmptyFileNeedsNoCall(t *testing.T) {
	f := newRecentFixture(t)
	f.write("")
	f.must(f.update())
	f.must(f.promote())
	if f.read() != "" {
		t.Fatal("empty file rewritten")
	}
	f.calls(0)
}

func TestRecentHandDeletionHoldsAgainstOldEvidence(t *testing.T) {
	f := newRecentFixture(t)
	f.write(managedRecent())
	f.session("s", said("fact", time.Hour))
	f.reply(addRecent("Active work", "Unwanted", 1))
	f.must(f.update())
	f.has("Unwanted")
	f.write(managedRecent())
	f.say("s", said("old restatement", 30*time.Minute))
	f.reply(addRecent("Active work", "Unwanted", 1))
	f.must(f.update())
	f.lacks("Unwanted")
}

func TestRecentConvertsUnknownLayoutOnceWithBackup(t *testing.T) {
	legacy := "## Current state\n\n### User / preferences\n- Likes tea\n- password: hunter2hunter2\n"
	f := newRecentFixture(t)
	f.write(legacy)

	f.reply() // a response that keeps nothing must not erase the file
	if err := f.promote(); err == nil || !strings.Contains(err.Error(), "kept no usable item") {
		t.Fatalf("error = %v", err)
	}
	if f.read() != legacy {
		t.Fatal("failed conversion changed the file")
	}
	if _, err := os.Stat(f.path + ".bak"); !os.IsNotExist(err) {
		t.Fatal("failed conversion left a backup")
	}

	f.must(os.WriteFile(f.path+".bak", []byte("someone else's backup"), 0o644))
	f.reply(addRecent("Rules and preferences", "Likes tea", 1))
	f.must(f.promote())
	f.has("### Rules and preferences\n\n- Likes tea [" + day(0) + "]")
	if strings.Contains(f.prompt(), "hunter2") || !strings.Contains(f.prompt(), "Likes tea") {
		t.Fatal("conversion prompt is unsafe or incomplete")
	}
	backups, err := filepath.Glob(f.path + ".*.bak")
	f.must(err)
	if len(backups) != 1 {
		t.Fatalf("backups = %v", backups)
	}
	data, err := os.ReadFile(backups[0])
	f.must(err)
	info, err := os.Stat(backups[0])
	f.must(err)
	if string(data) != legacy || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("backup = %q, mode %o", data, info.Mode().Perm())
	}
	if other, _ := os.ReadFile(f.path + ".bak"); string(other) != "someone else's backup" {
		t.Fatal("existing backup overwritten")
	}
	f.must(f.promote())
	f.calls(2)
}

func TestRecentMissingFileRebuildsFromFragments(t *testing.T) {
	for _, writer := range []string{"update-recent", "promote"} {
		t.Run(writer, func(t *testing.T) {
			f := newRecentFixture(t)
			run := f.promote
			if writer == "update-recent" {
				run = f.update
			}
			f.fragment("fragments/host.md", "Host is alpha", "manual", time.Now().Add(-5*24*time.Hour))
			f.fragment("fragments/huge.md", strings.Repeat("x", DefaultUpdateRecentFragmentChars), "manual", time.Now().Add(-6*24*time.Hour))
			watermark := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
			f.must(f.store.SetMeta(context.Background(), memoryPromoteMetaKey(f.agent), watermark))
			f.session("old", said("consumed long ago", 5*24*time.Hour))
			f.must(f.store.SetMeta(context.Background(), updateRecentOffsetMetaKey("old"), "1"))

			f.reply(addRecent("Infrastructure and quirks", "Host is alpha", 1))
			f.must(run())
			f.has("- Host is alpha [" + day(5*24*time.Hour) + "]")
			if prompt := f.prompt(); strings.Contains(prompt, "consumed long ago") || strings.Contains(prompt, "huge.md") {
				t.Fatal("rebuild replayed old sessions or ignored its bound")
			}
			if f.meta(memoryPromoteMetaKey(f.agent)) != watermark {
				t.Fatal("rebuild moved the promotion watermark")
			}
			f.must(run())
			f.calls(1)
		})
	}
}

func TestRecentDatesMinedFragmentsBySource(t *testing.T) {
	ctx := context.Background()
	f := newRecentFixture(t)
	told := time.Now().Add(-4 * 24 * time.Hour).Truncate(time.Millisecond)
	f.session("s", session.Message{TextContent: "the fact", CreatedAt: told}, said("late import", 6*24*time.Hour), said("later chat", time.Hour))
	resolve := func(path string) recentSource {
		t.Helper()
		frag, err := f.store.GetFragment(ctx, f.agent, path)
		f.must(err)
		source, err := recentFragmentSource(ctx, f.store, f.sessions, *frag)
		f.must(err)
		return source
	}

	link := func(path, sessionID string) {
		t.Helper()
		frag, err := f.store.GetFragment(ctx, f.agent, path)
		f.must(err)
		f.must(f.store.AddFragmentSourceForID(ctx, f.agent, path, frag.ID, sessionID, 0, 2))
	}

	f.fragment("mined.md", "fact", memorydb.DefaultSourceMine, time.Now())
	if !resolve("mined.md").Unresolved {
		t.Error("a mined fact without links claimed a time")
	}
	link("mined.md", "s")
	if got := resolve("mined.md"); got.Unresolved || !got.At.Equal(told) {
		t.Errorf("mined fact dated %+v, want %v", got, told)
	}
	f.fragment("gone.md", "fact", memorydb.DefaultSourceMine, time.Now())
	link("gone.md", "deleted-session")
	if !resolve("gone.md").Unresolved {
		t.Error("an unreadable session gave a time")
	}
	// A manual correction outdates the link, which has second precision.
	corrected := time.Now().Add(2 * time.Second)
	f.exec(fmt.Sprintf(`UPDATE memory_fragments SET content = 'corrected', updated_at = '%s' WHERE path = 'mined.md'`, corrected.UTC().Format("2006-01-02 15:04:05.999999999Z07:00")))
	if got := resolve("mined.md"); got.Unresolved || got.At.Before(corrected.Add(-time.Millisecond)) {
		t.Errorf("hand correction dated %+v, want %v", got, corrected)
	}
}

func TestPromotionWatermarkIsExact(t *testing.T) {
	ctx := context.Background()
	f := newRecentFixture(t)
	f.write(managedRecent())
	f.fragment("a.md", "fact a", "manual", time.Now())
	f.reply()
	f.must(f.promote())
	f.must(f.promote()) // same second: a truncated watermark would repeat a.md
	f.calls(1)

	// A narrow --since leaves older unread fragments pending.
	f.fragment("old.md", "fact old", "manual", time.Now().Add(-time.Hour))
	f.must(f.store.SetMeta(ctx, memoryPromoteMetaKey(f.agent), time.Now().Add(-2*time.Hour).UTC().Format(time.RFC3339)))
	f.fragment("b.md", "fact b", "manual", time.Now())
	f.reply()
	f.must(Promote(PromoteOptions{Env: f.env, Since: time.Minute, RecentMaxBytes: DefaultRecentMaxBytes}))
	f.reply()
	f.must(f.promote())
	if !strings.Contains(f.prompt(), "fact old") {
		t.Fatal("--since marked an unread fragment promoted")
	}

	// A fragment dated after the run started waits for a later run.
	f.fragment("future.md", "fact future", "manual", time.Now().Add(time.Hour))
	f.must(f.promote())
	f.calls(3)
}

func TestRecentAliasesShareStateAndKeepLinks(t *testing.T) {
	f := newRecentFixture(t)
	real := filepath.Join(t.TempDir(), "real", "recent.md")
	// The link is dangling and its target directory is missing.
	if err := os.Symlink(real, f.path); err != nil {
		if runtime.GOOS == "windows" && errors.Is(err, os.ErrPermission) {
			t.Skipf("cannot create symlink: %v", err)
		}
		t.Fatal(err)
	}
	f.session("s", said("fact", time.Hour))
	f.reply(addRecent("Active work", "Linked", 1))
	f.must(f.update())
	if info, err := os.Lstat(f.path); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink replaced")
	}
	f.has("Linked")
	viaLink, err := canonicalRecentPath(f.path)
	f.must(err)
	direct, err := canonicalRecentPath(real)
	f.must(err)
	if viaLink != direct {
		t.Fatalf("%s != %s", viaLink, direct)
	}
}

func TestRecentDryRunWritesNothing(t *testing.T) {
	f := newRecentFixture(t)
	f.write("Free-form notes")
	f.session("s", said("fact", time.Hour))
	f.env.DryRun = true
	f.reply(addRecent("Active work", "Previewed", 1))
	f.must(f.update())
	if f.read() != "Free-form notes" || f.meta(updateRecentOffsetMetaKey("s")) != "" {
		t.Fatal("dry run changed the file or a checkpoint")
	}
	entries, err := os.ReadDir(filepath.Dir(f.path))
	f.must(err)
	if len(entries) != 1 {
		t.Fatalf("dry run left files: %v", entries)
	}
}

func TestRecentStateNeverStoresMemoryText(t *testing.T) {
	f := newRecentFixture(t)
	f.write(managedRecent("- Distinctive old plan"))
	f.session("s", said("fact", 0))
	f.reply(replaceRecent(2, "Distinctive new plan", 1))
	f.must(f.update())
	f.has("Distinctive new plan")
	db, err := sql.Open("sqlite", f.dbPath)
	f.must(err)
	defer db.Close()
	var states, leaks int
	f.must(db.QueryRow(`SELECT count(*), count(*) FILTER (WHERE value LIKE '%istinctive%') FROM memory_meta WHERE key LIKE 'recent_%'`).Scan(&states, &leaks))
	if states != 1 || leaks != 0 {
		t.Fatalf("states = %d, leaks = %d", states, leaks)
	}
}

func captureMemoryStdout(t *testing.T, run func()) string {
	t.Helper()
	out, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	must.NoErr(t, err)
	defer out.Close()
	old := os.Stdout
	os.Stdout = out
	defer func() { os.Stdout = old }()
	run()
	data, err := os.ReadFile(out.Name())
	must.NoErr(t, err)
	return string(data)
}

func TestRecentUnknownHeadingIsConvertedNotLeaked(t *testing.T) {
	const private = "FIXTURE_PRIVATE_3412"
	f := newRecentFixture(t)
	f.env.LoadConfig = func() (*config.Config, error) {
		cfg := &config.Config{}
		cfg.Memory.Secrets.Patterns = []string{`FIXTURE_PRIVATE_\d+`}
		return cfg, nil
	}
	f.env.DryRun = true
	content := strings.Replace(managedRecent(), "00:00Z)", "00:00Z) "+private, 1)
	f.write(content)
	f.fragment("a.md", "fact", "manual", time.Now())
	eng := engine.NewEngine(f.provider, nil)
	cfg, err := f.env.LoadConfig()
	f.must(err)
	f.reply(addRecent("Rules and preferences", "Kept", 2))
	out := captureMemoryStdout(t, func() {
		_, err = runMemoryPromoteFlow(context.Background(), f.env, cfg, eng, f.store, memoryPromoteOptions{Agent: f.agent, DryRun: true})
	})
	f.must(err)
	if strings.Contains(out, private) || strings.Contains(f.prompt(), private) || !strings.Contains(out, "- Kept [") || f.read() != content {
		t.Fatalf("output:\n%s", out)
	}
}

func TestRecentBackupNeverTrustsLinksOrPublicFiles(t *testing.T) {
	const legacy = "Free-form notes"
	for name, plant := range map[string]func(f *recentFixture) error{
		"symlink to recent.md": func(f *recentFixture) error { return os.Symlink("recent.md", f.path+".bak") },
		"public copy": func(f *recentFixture) error {
			name := f.path + ".bak"
			f.must(os.WriteFile(name, []byte(legacy), 0o600))
			return os.Chmod(name, 0o644) // exercise a public backup even under umask 077
		},
		"private copy": func(f *recentFixture) error { return os.WriteFile(f.path+".bak", []byte(legacy), 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("Unix permissions and links")
			}
			f := newRecentFixture(t)
			f.write(legacy)
			f.must(plant(f))
			f.reply(addRecent("Rules and preferences", "Converted", 1))
			f.must(f.promote())
			f.has("Converted")
			backups, err := filepath.Glob(f.path + ".*.bak")
			f.must(err)
			if name == "private copy" {
				if len(backups) != 0 {
					t.Fatalf("identical private backup was not reused: %v", backups)
				}
				return
			}
			if len(backups) != 1 {
				t.Fatalf("backups = %v", backups)
			}
			data, err := os.ReadFile(backups[0])
			f.must(err)
			if string(data) != legacy {
				t.Fatalf("backup = %q", data)
			}
		})
	}
}

func TestRecentEditDuringConversionLeavesNoBackup(t *testing.T) {
	f := newRecentFixture(t)
	f.write("Free-form notes")
	f.reply(addRecent("Active work", "Converted", 1))
	f.wrapped = editsDuring{f.provider, func() { f.write("Newer notes") }}
	if err := f.promote(); err == nil || !strings.Contains(err.Error(), "changed while") {
		t.Fatalf("error = %v", err)
	}
	backups, err := filepath.Glob(f.path + "*.bak")
	f.must(err)
	if len(backups) != 0 || f.read() != "Newer notes" {
		t.Fatalf("backups = %v, file %q", backups, f.read())
	}
}

func TestRecentExpiredConversionSaysWhatToDo(t *testing.T) {
	f := newRecentFixture(t)
	f.write("Free-form notes")
	changed := time.Now().AddDate(0, 0, -60)
	f.must(os.Chtimes(f.path, changed, changed))
	f.reply(addRecent("Active work", "Long finished", 1))
	err := f.promote()
	if err == nil {
		t.Fatal("expired conversion succeeded")
	}
	for _, want := range []string{"expired-evidence=1", changed.UTC().Format(recentDay), "archive", "rewrite", "unchanged"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if f.read() != "Free-form notes" {
		t.Fatal("file changed")
	}
}

func TestRecentUndatedEvidenceIsAddOnlyToday(t *testing.T) {
	now := time.Now().UTC()
	input := recentInput{Sources: []recentSource{{}}}
	editor := recentEditor{Protection: defaultProtection}
	run := editor.open(recentFile{Content: managedRecent(), Exists: true, ModTime: now}, recentState{}, &input, now)
	if got := input.Sources[0]; !got.Unresolved || !got.At.Equal(now) {
		t.Fatalf("source = %+v", got)
	}
	run.ledger.apply(rawEdits(t, addRecent("Rules and preferences", "Undated", 1), removeRecent(1, 1)), input.Sources, now, defaultProtection)
	if body := renderRecentBody(run.ledger.Items); !strings.Contains(body, keptRule) || !strings.Contains(body, "- Undated ["+now.Format(recentDay)+"]") {
		t.Fatalf("items:\n%s", body)
	}
	if label := (recentSource{}).label(1); !strings.Contains(label, "add only") {
		t.Fatalf("label = %q", label)
	}
}

func TestRecentIdlePromotionNeedsNoProvider(t *testing.T) {
	f := newRecentFixture(t)
	f.env.LoadConfig = func() (*config.Config, error) {
		return &config.Config{DefaultProvider: "missing", Providers: map[string]config.ProviderConfig{"missing": {Type: "no-such-type"}}}, nil
	}
	f.write(managedRecent("- Finished ["+day(8*24*time.Hour)+"]", "- Added by hand"))
	consolidate := func(apply bool) error {
		return Consolidate(ConsolidateOptions{Env: f.env, Apply: apply, RecentMaxBytes: DefaultRecentMaxBytes, HalfLife: 30})
	}
	f.must(consolidate(false))
	f.has("Finished")
	f.must(consolidate(true))
	f.lacks("Finished")
	f.must(f.promote())

	f.fragment("a.md", "fact", "manual", time.Now())
	before := f.read()
	if f.promote() == nil || consolidate(true) == nil {
		t.Fatal("invalid provider accepted once there was evidence")
	}
	if f.read() != before || f.meta(memoryPromoteMetaKey(f.agent)) != "" {
		t.Fatal("provider failure changed the file or watermark")
	}
	f.calls(0)
}

func TestRecentIdleUpdateLeavesCheckpointAlone(t *testing.T) {
	f := newRecentFixture(t)
	f.write(managedRecent())
	f.must(f.update())
	key := memoryUpdateRecentMetaKey(f.agent)
	if got := f.meta(key); got != "" {
		t.Fatalf("empty run wrote checkpoint %q", got)
	}
	f.session("s", said("fact", time.Hour))
	f.reply()
	f.must(f.update())
	want := f.meta(key)
	f.must(f.update())
	if got := f.meta(key); want == "" || got != want {
		t.Fatalf("checkpoint = %q, want %q", got, want)
	}
	// A session that changed without new messages is listed only once more.
	f.updatedAt("s", time.Now())
	f.must(f.update())
	if got := f.meta(key); got == want {
		t.Fatal("checkpoint stayed behind a session with nothing to read")
	}
	f.calls(1)
}
