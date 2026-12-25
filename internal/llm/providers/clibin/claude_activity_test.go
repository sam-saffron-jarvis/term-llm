package clibin

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestClaudeActivityQuietIsAdvisory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		events := make(chan core.Event, 8)
		w := newClaudeStartup(true)
		w.start(1, cancel)
		w.watchActivity(eventSender{ctx: ctx, ch: events})
		wantPhase := func(want string) {
			t.Helper()
			if phase, _ := w.activity(); phase != want {
				t.Fatalf("phase=%q, want %q", phase, want)
			}
		}
		wait := func(duration time.Duration, count int) {
			t.Helper()
			time.Sleep(duration) // virtual time
			synctest.Wait()
			must.NoErr(t, ctx.Err())
			if len(events) != count {
				t.Fatalf("got %d warnings, want %d", len(events), count)
			}
		}
		wantPhase("starting")
		w.observeLine(`{"type":"stream_event","event":{"type":"message_start"}}`)
		wait(stream.StallTimeout/2, 0)
		w.observeLine(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"private"}}}`)
		wantPhase("thinking")
		wait(stream.StallTimeout/2, 0)
		w.observeLine(`{"type":"stream_event","event":{"type":"ping"}}`)
		wait(stream.StallTimeout/2, 1)
		wantPhase("quiet")
		wait(2*stream.StallTimeout, 1)
		if e := <-events; e.Type != core.EventPhase || !strings.HasPrefix(e.Text, core.WarningPhasePrefix) || !strings.Contains(e.Text, "thinking") || strings.Contains(e.Text, "private") {
			t.Fatalf("unexpected warning: %+v", e)
		}
		w.observeLine(`{"type":"system","subtype":"api_retry"}`)
		wantPhase("retrying")
		wait(stream.StallTimeout, 1)
		w.observeLine(`{"type":"streamlined_text","text":"resumed"}`)
		wantPhase("responding")
		endFirst, endSecond := w.toolStarted(), w.toolStarted()
		wait(20*time.Minute, 1)
		endFirst()
		wait(20*time.Minute, 1)
		wantPhase("tool")
		endSecond()
		wantPhase("waiting_for_model")
		wait(stream.StallTimeout-time.Second, 1)
		wait(time.Second, 2)
		w.observeLine(`{"type":"system","subtype":"thinking_tokens"}`)
		wantPhase("thinking")
		w.observeLine(`{"type":"result","result":"done"}`)
		wantPhase("")
		wait(2*stream.StallTimeout, 2)
		must.NoErr(t, w.finish(ctx, 0))
	})
}

func TestClaudeActivityStopDuringTool(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newClaudeStartup(true)
		events := make(chan core.Event, 1)
		w.watchActivity(eventSender{ctx: t.Context(), ch: events})
		w.observeLine(`{"type":"assistant"}`)
		end := w.toolStarted()
		must.NoErr(t, w.finish(t.Context(), 0))
		end() // MCP handler can outlive this subprocess.
		time.Sleep(2 * stream.StallTimeout)
		synctest.Wait()
		if phase, _ := w.activity(); phase != "" || len(events) != 0 {
			t.Fatalf("late progress after shutdown: phase=%q warnings=%d", phase, len(events))
		}
	})
}
