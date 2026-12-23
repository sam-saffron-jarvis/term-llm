package serve

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/process"
	"github.com/term-llm/term-llm/internal/restart"
	"github.com/term-llm/term-llm/internal/session"
)

const (
	noticeSession = "wake-parent"
	noticeText    = "Queued job job_1 (developer) succeeded"
	noticeLine    = "user: " + noticeText
)

// noticeFixture is a server with a saved chat that no turn has loaded yet.
type noticeFixture struct {
	srv      *serveServer
	store    *session.SQLiteStore
	rt       *serveRuntime
	provider *gatedFirstTurnProvider
	release  func() // lets the first request through
	path     string // of the store
}

func newNoticeFixture(t *testing.T, mock *mockprovider.MockProvider) noticeFixture {
	t.Helper()
	provider := newGatedFirstTurnProvider(mock)
	path := filepath.Join(t.TempDir(), "session.db")
	srv, store, rt := newAgentWakeFixtureAt(t, provider, path)
	release := sync.OnceFunc(func() { close(provider.release) })
	t.Cleanup(release)
	for _, message := range []core.Message{core.UserText("start a job"), core.AssistantText("started")} {
		if err := store.AddMessage(t.Context(), noticeSession, session.NewMessage(noticeSession, message, -1)); err != nil {
			t.Fatal(err)
		}
	}
	return noticeFixture{srv, store, rt, provider, release, path}
}

func (f noticeFixture) notify(t *testing.T) {
	t.Helper()
	info := core.JobNotificationProvenance{JobID: "job_1", RunID: "run_1", Agent: "developer", Status: "succeeded"}
	if err := f.srv.notifyQueuedAgentWebNotice(t.Context(), "run_1", noticeSession, noticeText, info); err != nil {
		t.Fatal(err)
	}
}

// start sends a message and waits until the model has it.
func (f noticeFixture) start(t *testing.T, req core.Request) *responseRun {
	t.Helper()
	prompt := core.UserText("long work")
	prompt.ClientMessageID = "client-work"
	req.SessionID, req.Model, req.Tools = noticeSession, "fast", []core.ToolSpec{(&echoTool{}).Spec()}
	run, err := f.srv.startResponseRun(f.rt, true, false, []core.Message{prompt}, req, noticeSession, startResponseRunOptions{uiSession: true})
	if err != nil {
		t.Fatal(err)
	}
	f.waitForModel(t)
	return run
}

func (f noticeFixture) waitForModel(t *testing.T) {
	t.Helper()
	select {
	case <-f.provider.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("no request")
	}
}

func (f noticeFixture) stop(t *testing.T, run *responseRun) {
	t.Helper()
	if _, err := f.srv.stopConversation(t.Context(), noticeSession, stopTarget{ResponseID: run.id, Epoch: run.runEpoch}); err != nil {
		t.Fatal(err)
	}
	waitActiveRunSettled(t, run)
	waitForServeCondition(t, 3*time.Second, func() bool { return f.srv.responseRuns.steeringTransition(noticeSession) == nil }, "stop to settle")
}

func (f noticeFixture) saved(t *testing.T) []string {
	t.Helper()
	rows, err := f.store.GetMessages(context.Background(), noticeSession, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	messages := make([]core.Message, len(rows))
	for i, row := range rows {
		messages[i] = row.ToLLMMessage()
	}
	return messageLines(messages)
}

// checkChat checks that the chat is as wanted and that the model reads all of
// it with the next message.
func (f noticeFixture) checkChat(t *testing.T, want []string) {
	t.Helper()
	want = append([]string{"user: start a job", "assistant: started"}, want...)
	if got := f.saved(t); !slices.Equal(got, want) {
		t.Fatalf("chat with the notice:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	next := core.UserText("what now?")
	next.ClientMessageID = "client-next"
	if _, err := f.rt.Run(t.Context(), true, false, []core.Message{next}, core.Request{SessionID: noticeSession}); err != nil {
		t.Fatal(err)
	}
	want = append(want, "user: what now?")
	requests := f.provider.RecordedRequests()
	if got := messageLines(requests[len(requests)-1].Messages); !slices.Equal(got, want) {
		t.Fatalf("model read:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := f.saved(t); !slices.Equal(got, append(want, "assistant: ok")) {
		t.Fatalf("chat after the next message:\n%s", strings.Join(got, "\n"))
	}
	rows, err := f.store.GetMessages(t.Context(), noticeSession, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.TextContent == noticeText {
			if info, ok := core.JobNotificationOf(row.Parts); !ok || info.JobID != "job_1" {
				t.Errorf("notice isn't shown as a job: %+v", row.Parts)
			}
		}
	}
}

func messageLines(messages []core.Message) []string {
	var lines []string
	for _, message := range messages {
		if text := core.MessageText(message); text != "" {
			lines = append(lines, string(message.Role)+": "+text)
		}
	}
	return lines
}

// A job can end while its session isn't loaded, while a turn is being stopped,
// and so on. The model has to read the notice with the next message at the
// latest, and the rest of the chat has to stay.
func TestJobNoticeReachesModel(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answers []string
		deliver func(t *testing.T, f noticeFixture)
		want    []string // follows the two saved messages
	}{
		{
			name: "session not loaded",
			deliver: func(t *testing.T, f noticeFixture) {
				f.srv.sessionMgr.mu.Lock()
				delete(f.srv.sessionMgr.sessions, noticeSession)
				f.srv.sessionMgr.mu.Unlock()
				f.notify(t)
			},
			want: []string{noticeLine},
		},
		{
			name: "chat not loaded",
			deliver: func(t *testing.T, f noticeFixture) {
				f.srv.cfg.ui = false // A headless host starts no turn for it.
				f.notify(t)
			},
			want: []string{noticeLine},
		},
		{
			name: "its own turn is stopped",
			deliver: func(t *testing.T, f noticeFixture) {
				f.notify(t)
				f.waitForModel(t)
				run, ok := f.srv.responseRuns.get(f.srv.responseRuns.activeRunID(noticeSession))
				if !ok {
					t.Fatal("no turn for the notice")
				}
				if run.clientMessageID != "" {
					t.Errorf("web UI waits for a message with ID %q", run.clientMessageID)
				}
				f.stop(t, run)
			},
			want: []string{noticeLine},
		},
		{
			name: "queued in a turn that is stopped",
			deliver: func(t *testing.T, f noticeFixture) {
				run := f.start(t, core.Request{})
				f.notify(t)
				if queued := f.rt.engine.ListPendingSteering(); len(queued) != 1 {
					t.Fatalf("queued = %+v", queued)
				}
				f.stop(t, run)
			},
			want: []string{"user: long work", noticeLine},
		},
		{
			name:    "a turn that takes no guidance",
			answers: []string{"done"},
			deliver: func(t *testing.T, f noticeFixture) {
				run := f.start(t, core.Request{MaxTurns: 1})
				f.notify(t)
				f.release()
				waitActiveRunSettled(t, run)
			},
			want: []string{"user: long work", "assistant: done", noticeLine},
		},
		{
			name: "during a compaction",
			deliver: func(t *testing.T, f noticeFixture) {
				compaction, err := f.rt.prepareCompaction(t.Context(), noticeSession)
				if err != nil {
					t.Fatal(err)
				}
				f.notify(t)
				// It would end up before the summary, which the model never reads.
				if slices.Contains(f.saved(t), noticeLine) {
					t.Error("notice saved during the compaction")
				}
				f.rt.finishCompactionActivityWithRelease(nil, func() {
					compaction.release()
					f.rt.mu.Lock() // Something else looks at the session.
					time.AfterFunc(20*time.Millisecond, f.rt.mu.Unlock)
				})
			},
			want: []string{noticeLine},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockprovider.NewMockProvider("debug")
			for _, answer := range append(tc.answers, "ok") {
				mock.AddTextResponse(answer)
			}
			f := newNoticeFixture(t, mock)
			tc.deliver(t, f)
			f.release()
			f.checkChat(t, tc.want)
		})
	}
}

func TestJobNoticeUsedByTurnIsNotSavedAgain(t *testing.T) {
	mock := mockprovider.NewMockProvider("debug").AddToolCall("call", "echo", map[string]any{"input": "x"}).AddTextResponse("done")
	f := newNoticeFixture(t, mock)
	run := f.start(t, core.Request{MaxTurns: 5})
	f.notify(t)
	f.release()
	waitActiveRunSettled(t, run)
	want := []string{"user: start a job", "assistant: started", "user: long work", noticeLine, "assistant: done"}
	if got := f.saved(t); !slices.Equal(got, want) {
		t.Fatalf("chat:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if held := f.rt.jobNotices.Held(); len(held) != 0 {
		t.Fatalf("still held: %+v", held)
	}
}

// Jobs or a terminal can run in another process, which can't tell this one about
// its changes to a chat that is loaded here.
func TestChatChangedByAnotherProcess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, other *serveServer)
		want   []string
	}{
		{
			name:   "job notice",
			change: func(t *testing.T, other *serveServer) { noticeFixture{srv: other}.notify(t) },
			want:   []string{noticeLine},
		},
		{
			name: "turn in a terminal",
			change: func(t *testing.T, other *serveServer) {
				for _, message := range []core.Message{core.UserText("typed there"), core.AssistantText("answered there")} {
					if err := other.store.AddMessage(t.Context(), noticeSession, session.NewMessage(noticeSession, message, -1)); err != nil {
						t.Fatal(err)
					}
				}
			},
			want: []string{"user: typed there", "assistant: answered there"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNoticeFixture(t, mockprovider.NewMockProvider("debug").AddTextResponse("done").AddTextResponse("ok"))
			run := f.start(t, core.Request{})
			f.release()
			waitActiveRunSettled(t, run)

			store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: f.path})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			tc.change(t, &serveServer{store: store})
			f.checkChat(t, append([]string{"user: long work", "assistant: done"}, tc.want...))
		})
	}
}

// A job can end while a turn waits for a server reload. The turn has stopped
// between a tool call and its result then, where a message isn't allowed.
func TestJobNoticeDuringReload(t *testing.T) {
	for _, tc := range []struct {
		name       string
		newProcess bool
		cutShort   bool // the turn is stopped while it waits, or can't resume
	}{
		{name: "reload fails"},
		{name: "reload fails and turn is stopped", cutShort: true},
		{name: "new process", newProcess: true},
		{name: "new process can't resume", newProcess: true, cutShort: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := restart.Default
			coordinator := &restart.Coordinator{}
			restart.Default = coordinator
			t.Cleanup(func() { restart.Default = previous })
			t.Cleanup(process.Start("test", os.Args[0]).Stop)

			want, answers := []string{"user: long work", "assistant: done", noticeLine}, []string{"done", "ok"}
			if tc.cutShort {
				want, answers = []string{"user: long work", noticeLine}, []string{"ok"}
			}
			mock, nextMock := mockprovider.NewMockProvider("debug"), mockprovider.NewMockProvider("debug")
			mock.AddToolCall("call", "echo", map[string]any{"input": "x"})
			for _, answer := range answers {
				mock.AddTextResponse(answer)
				nextMock.AddTextResponse(answer)
			}
			f := newNoticeFixture(t, mock)
			if err := f.srv.installWebReload(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(f.srv.reloadRunsUnregister)
			handoff, resume := make(chan webReloadState, 1), make(chan struct{})
			unbind, err := coordinator.Bind(t.Context(), func(ctx context.Context) error {
				handoff <- readWebHandoff(t)
				select {
				case <-resume:
				case <-ctx.Done():
				}
				return errors.New("no new process in tests")
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(unbind)

			_, jobEnded, err := coordinator.Root(t.Context()) // A reload waits for jobs.
			if err != nil {
				t.Fatal(err)
			}
			run := f.start(t, core.Request{MaxTurns: 5})
			coordinator.Request()
			f.release()
			waitForServeCondition(t, 3*time.Second, func() bool {
				run.mu.Lock()
				defer run.mu.Unlock()
				return run.reloadContinuation != nil
			}, "turn to wait for the reload")
			f.notify(t)
			if slices.Contains(f.saved(t), noticeLine) {
				t.Error("notice saved in the middle of the turn")
			}
			if tc.cutShort && !tc.newProcess && !run.cancelRun() {
				t.Fatal("turn not stopped")
			}
			jobEnded()
			if !tc.newProcess {
				close(resume)
				waitActiveRunSettled(t, run)
				f.checkChat(t, want)
				return
			}

			state := <-handoff
			if tc.cutShort {
				state.Runs[0].Engine = nil
			}
			restart.Default = &restart.Coordinator{}
			next := newNoticeFixture(t, nextMock)
			next.store, next.srv.store, next.rt.store = f.store, f.store, f.store
			next.release()
			next.srv.restoreWebRuns(state)
			waitForServeCondition(t, 3*time.Second, func() bool { return next.srv.responseRuns.activeRunID(noticeSession) == "" }, "resumed turn to end")
			next.checkChat(t, want)
			close(resume)
			waitActiveRunSettled(t, run)
		})
	}
}

// readWebHandoff reads what the next process would.
func readWebHandoff(t *testing.T) webReloadState {
	t.Helper()
	var state struct{ Payload webReloadState }
	for _, env := range process.HandoffEnviron() {
		_, path, _ := strings.Cut(env, "=")
		raw, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(raw, &state)
		}
		if err != nil {
			t.Error(err)
		}
	}
	return state.Payload
}

// The web UI resends a message if it can't tell whether the server got it.
func TestResentMessageBeforeJobNoticeIsKnown(t *testing.T) {
	f := newNoticeFixture(t, mockprovider.NewMockProvider("debug"))
	f.srv.cfg.ui = false
	prompt := core.UserText("long work")
	prompt.ClientMessageID = "client-work"
	if err := f.store.AddMessage(t.Context(), noticeSession, session.NewMessage(noticeSession, prompt, -1)); err != nil {
		t.Fatal(err)
	}
	resend := func() error {
		_, err := f.srv.claimUIFollowUp(t.Context(), true, false, f.rt, true, noticeSession, []core.Message{prompt})
		return err
	}
	if err := resend(); err != nil {
		t.Fatalf("unanswered message: %v", err)
	}
	f.notify(t)
	if err := resend(); !errors.Is(err, errResponseClientMessageAlreadyCommitted) {
		t.Fatalf("message before the notice: %v", err)
	}
}
