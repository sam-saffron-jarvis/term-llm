package jobs

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestControlScheduleAndManual(t *testing.T) {
	m := newJobsV2ManagerWithoutLoops(t)
	for _, tc := range []struct {
		trigger TriggerType
		config  string
	}{
		{TriggerOnce, `{"run_at":"2090-01-01T00:00:00Z"}`},
		{TriggerManual, `{}`},
		{TriggerCron, `{"expression":"*/10 * * * *","timezone":"Australia/Sydney"}`},
	} {
		j, err := m.CreateJob(Job{
			Name: string(tc.trigger), Enabled: true,
			TriggerType: tc.trigger, TriggerConfig: json.RawMessage(tc.config),
			RunnerType: RunnerProgram, RunnerConfig: json.RawMessage(`{"command":"never-run"}`),
		})
		must.NoErr(t, err)
		control := func(op string, allowed bool) controlReceipt {
			t.Helper()
			result, err := m.control(t.Context(), controlRequest{ID: j.ID, Op: op, IfName: j.Name})
			if allowed {
				must.NoErr(t, err)
			} else if !errors.Is(err, errControlConflict) {
				t.Fatalf("%s %s: got %+v %v", j.Name, op, result, err)
			}
			return result
		}
		_, err = m.control(t.Context(), controlRequest{ID: j.ID, Op: "run_now", IfName: "different"})
		if !errors.Is(err, errControlConflict) {
			t.Fatal("stale name accepted")
		}
		run := control("run_now", tc.trigger != TriggerOnce)
		control("run_now", false)
		latest, err := m.GetJob(j.ID)
		must.NoErr(t, err)
		if j.NextRunAt != nil && !j.NextRunAt.Equal(*latest.NextRunAt) {
			t.Fatal("run now changed schedule")
		}
		control("pause", tc.trigger == TriggerCron)
		control("pause", false)
		if tc.trigger == TriggerCron {
			paused, err := m.GetJob(j.ID)
			must.NoErr(t, err)
			if paused.Enabled || paused.NextRunAt != nil {
				t.Fatal("still scheduled")
			}
			control("run_now", false)
			if err = m.scheduleOne(j, time.Now()); !errors.Is(err, errControlConflict) {
				t.Fatalf("stale schedule: %v", err)
			}
			r, err := m.GetRun(run.RunID)
			must.NoErr(t, err)
			if r.Status != RunQueued || r.Trigger != "manual" {
				t.Fatal("pause touched queued work")
			}
		}
		control("resume", tc.trigger == TriggerCron)
		control("resume", false)
		after, err := m.GetJob(j.ID)
		must.NoErr(t, err)
		if !after.Enabled || string(after.RunnerConfig) != string(j.RunnerConfig) || string(after.TriggerConfig) != tc.config || tc.trigger == TriggerCron && after.NextRunAt == nil {
			t.Fatal("configuration or schedule changed unexpectedly")
		}
	}
}
