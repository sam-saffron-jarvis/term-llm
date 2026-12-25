package serve

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type fakeActiveClock struct {
	origin  time.Time
	elapsed atomic.Int64
}

func newFakeActiveClock() *fakeActiveClock         { return &fakeActiveClock{origin: time.Now()} }
func (c *fakeActiveClock) now() time.Time          { return c.origin.Add(time.Duration(c.elapsed.Load())) }
func (c *fakeActiveClock) advance(d time.Duration) { c.elapsed.Add(int64(d)) }
func timeTestRun(r *responseRun, c *fakeActiveClock) {
	r.activeNow = c.now
	r.startActiveLocked(c.now(), &session.ResponseRunActiveCheckpoint{})
}

func appendActivePrompt(t *testing.T, r *responseRun, kind string) {
	t.Helper()
	must.NoErr(t, r.appendEvent("response."+kind+".prompt", map[string]any{"call_id": "ask", "approval_id": "approval", "is_shell": true}))
}

func checkActiveRun(t *testing.T, r *responseRun, want time.Duration, blocked bool) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if got := r.currentActive(r.activeTimeNow()); got != want || r.blocked != blocked {
		t.Fatalf("run %s: active=%v blocked=%v, want %v/%v", r.id, got, r.blocked, want, blocked)
	}
}

func TestResponseActiveStopwatch(t *testing.T) {
	for _, mode := range []string{"single", "ask first", "approval first", "bulk"} {
		t.Run(mode, func(t *testing.T) {
			c := newFakeActiveClock()
			r := newResponseRun("stopwatch", "test", "", "mock", 0, nil)
			timeTestRun(r, c) // deliberately no interaction projection callback/store
			c.advance(1200 * time.Microsecond)
			appendActivePrompt(t, r, "ask_user")
			c.advance(time.Second)
			checkActiveRun(t, r, 1200*time.Microsecond, true)
			if mode != "single" {
				appendActivePrompt(t, r, "approval")
			}
			c.advance(time.Minute)
			switch mode {
			case "single":
				r.resolveAskUserRecovery("ask")
			case "ask first":
				r.resolveAskUserRecovery("ask")
				c.advance(time.Minute)
				checkActiveRun(t, r, 1200*time.Microsecond, true)
				r.recordResolvedInteraction("approval", "approval", "accepted")
			case "approval first":
				r.resolveApprovalRecovery("approval")
				c.advance(time.Minute)
				checkActiveRun(t, r, 1200*time.Microsecond, true)
				r.recordResolvedInteraction("ask_user", "ask", "accepted")
			case "bulk":
				r.mu.Lock()
				r.resolvePendingInteractionsLocked("failed")
				r.mu.Unlock()
			}
			c.advance(1800 * time.Microsecond)
			checkActiveRun(t, r, 3*time.Millisecond, false)
			// The fake advances Go monotonic time via Add, and simulates a backwards
			// source for the defensive clamp (production elapsed uses Time.Sub).
			r.mu.Lock()
			before := r.currentActive(r.activeAnchor.Add(-time.Hour))
			r.mu.Unlock()
			if before != 1200*time.Microsecond {
				t.Fatalf("negative elapsed: %s", before)
			}
		})
	}
}

func TestResponseActiveFreezeWhileBlockedAndRetry(t *testing.T) {
	for _, outcome := range []string{"cancel", "timeout"} {
		t.Run(outcome, func(t *testing.T) {
			c := newFakeActiveClock()
			r := newResponseRun("frozen", "test", "", "mock", 0, func() {})
			timeTestRun(r, c)
			c.advance(3 * time.Second)
			appendActivePrompt(t, r, "approval")
			c.advance(time.Minute)
			var snapshots []*session.ResponseRunActiveCheckpoint
			r.finalizeLifecycle = func(session.ResponseRunState, int64, int) (session.AttentionState, error) {
				snapshots = append(snapshots, r.frozen)
				if !r.crediting {
					t.Error("sample taken without hiding uncredited work")
				}
				c.advance(time.Hour)
				return session.AttentionState{}, errors.New("fixture write failure")
			}
			if outcome == "cancel" {
				if _, ok := r.requestCancel(); !ok {
					t.Fatal("cancel not accepted")
				}
				r.resolveApprovalRecovery("approval") // Cancel cleanup can remove the prompt before the write.
				_, _ = r.finishCancelled(nil)
			} else {
				_, _ = r.fail(nil, "timeout", context.DeadlineExceeded.Error())
			}
			r.mu.Lock()
			_ = r.finalizeLifecycleLocked(session.ResponseRunFailed)
			r.mu.Unlock()
			if len(snapshots) != 2 || snapshots[0] == nil || snapshots[0] != snapshots[1] || snapshots[0].ActiveMs != 3000 {
				t.Fatalf("terminal retry samples: %+v", snapshots)
			}
		})
	}
}
