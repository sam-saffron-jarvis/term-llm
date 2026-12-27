package engine

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/term-llm/term-llm/internal/codemode"
)

func TestCodeModeSwarmCommitsOnlyOnSuccessfulSettlement(t *testing.T) {
	for _, tc := range []struct {
		name, vmStatus, wantStatus string
		cancel, abandon, expired   bool
		badState, recallWrite      bool
	}{
		{name: "complete", vmStatus: "completed", wantStatus: "completed"},
		{name: "failed", vmStatus: "failed", wantStatus: "failed"},
		{name: "cancelled VM", vmStatus: "cancelled", wantStatus: "cancelled"},
		{name: "explicit cancel", vmStatus: "completed", wantStatus: "cancelled", cancel: true},
		{name: "abandoned", vmStatus: "completed", wantStatus: "cancelled", abandon: true},
		{name: "expired recall", vmStatus: "completed", wantStatus: "failed", expired: true},
		{name: "state commit failure", vmStatus: "completed", wantStatus: "failed", badState: true},
		{name: "recall state write", vmStatus: "completed", wantStatus: "failed", recallWrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newCodeEngine()
				t.Cleanup(e.CloseCodeMode)
				run := &recallRun{sessionID: "swarm-settlement"}
				a, _ := recallRetentionCell(e, run, "cell", tc.expired || tc.recallWrite)
				var calls atomic.Int32
				var stagers sync.WaitGroup
				for range 8 {
					stagers.Go(func() {
						a.capability.stageSwarm(func() error { calls.Add(1); return nil })
					})
				}
				stagers.Wait()
				if tc.cancel {
					a.requestCancel()
				}
				if tc.abandon {
					a.abandon()
				}
				if tc.expired {
					e.endRecallRun(run)
				}
				state := json.RawMessage(`{"set":{"written":true}}`)
				if tc.badState {
					state = json.RawMessage(`{}`)
				}
				a.finish(codemode.Result{Status: tc.vmStatus, State: state})
				a.capability.stageSwarm(func() error { t.Error("late callback ran"); return nil })
				if late := a.capability.takeSwarmCommits(true); len(late) != 0 {
					t.Fatal("settled cell retained late or replayable callbacks")
				}
				var wantCalls int32
				if tc.wantStatus == "completed" {
					wantCalls = 8
				}
				if a.status != tc.wantStatus || calls.Load() != wantCalls {
					t.Fatalf("settled %q with %d callbacks; want %q with %d callbacks", a.status, calls.Load(), tc.wantStatus, wantCalls)
				}
			})
		})
	}
}

func TestCodeModeSwarmCommitFailureIsTerminalAndDoesNotUndoState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newCodeEngine()
		t.Cleanup(e.CloseCodeMode)
		run := &recallRun{sessionID: "swarm-commit-failure"}
		a, ctx := recallRetentionCell(e, run, "cell", false)
		release := make(chan struct{})
		a.capability.stageSwarm(func() error {
			<-release
			return errors.New("test collection error")
		})
		a.capability.stageSwarm(func() error { panic("test collection panic") })
		a.capability.stageSwarm(func() error {
			return errors.New("remaining callback ran")
		})
		go a.finish(codemode.Result{Status: "completed", State: json.RawMessage(`{"set":{"written":true}}`)})
		synctest.Wait()
		if got := string(e.codeModeSessions.store.State(run.sessionID)); got != `{"written":true}` {
			t.Errorf("state wasn't committed before callbacks: %s", got)
		}
		first, err := e.WaitCodeMode(ctx, a.id, 0, 0)
		if err != nil || first.Status != "running" {
			t.Errorf("settlement wasn't observable while callback ran: %+v (%v)", first, err)
		}
		close(release)
		synctest.Wait()
		for range 2 {
			result, err := e.WaitCodeMode(ctx, a.id, 0, 0)
			if err != nil || result.Status != "failed" || !result.IsError || result.ErrorCode != "swarm_commit_failed" || !result.StateCommitted {
				t.Fatalf("unexpected collection failure receipt: %+v (%v)", result, err)
			}
			for _, message := range []string{"test collection error", "outcome unknown", "remaining callback ran"} {
				if !strings.Contains(result.Error, message) {
					t.Errorf("result omitted %q: %q", message, result.Error)
				}
			}
		}
	})
}
