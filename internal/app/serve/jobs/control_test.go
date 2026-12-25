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

func TestControlPauseSurvivesPatch(t *testing.T) {
	m := newJobsV2ManagerWithoutLoops(t)
	j, err := m.CreateJob(Job{
		Name: "patch", Enabled: true, TriggerType: TriggerCron,
		TriggerConfig: json.RawMessage(`{"expression":"0 0 * * *","timezone":"UTC"}`),
		RunnerType:    RunnerProgram, RunnerConfig: json.RawMessage(`{"command":"never-run"}`),
	})
	must.NoErr(t, err)
	// An edit must not skip an already-due occurrence, even without a race.
	due := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	_, err = m.db.Exec(`UPDATE jobs_v2 SET next_run_at=? WHERE id=?`, due, j.ID)
	must.NoErr(t, err)
	edited, err := m.UpdateJobPatch(j.ID, JobRequest{TimeoutSeconds: 9})
	must.NoErr(t, err)
	if edited.NextRunAt == nil || !edited.NextRunAt.Equal(due) {
		t.Fatal("timeout edit skipped due start")
	}
	for i := range 32 {
		done := make(chan error, 1)
		go func() {
			_, err := m.UpdateJobPatch(j.ID, JobRequest{TimeoutSeconds: 10 + i})
			done <- err
		}()
		_, err := m.control(t.Context(), controlRequest{ID: j.ID, Op: "pause"})
		must.NoErr(t, <-done)
		must.NoErr(t, err)
		paused, err := m.GetJob(j.ID)
		must.NoErr(t, err)
		if paused.Enabled || paused.NextRunAt != nil || paused.TimeoutSeconds != 10+i {
			t.Fatalf("lost pause or edit on iteration %d", i)
		}
		if _, err := m.triggerJob(j, "run_now"); !errors.Is(err, errControlConflict) {
			t.Fatalf("stale manual start: %v", err)
		}
		enabled := true
		resumed, err := m.UpdateJobPatch(j.ID, JobRequest{Enabled: &enabled})
		must.NoErr(t, err)
		if !resumed.Enabled || resumed.NextRunAt == nil || !resumed.NextRunAt.After(due) {
			t.Fatal("resume did not restore schedule")
		}
	}
}

func TestControlManualAssignments(t *testing.T) {
	for _, tc := range []struct {
		name, labels string
		reusable     bool
	}{
		{"ordinary", `{"other":"private"}`, true},
		{"queued", `{"other":true,"term_llm_queue_agent":"ephemeral"}`, false},
		{"delegated", `{"hub_delegation":{"id":"private"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newJobsV2ManagerWithoutLoops(t)
			j, err := m.CreateJob(Job{
				Name: "ordinary-name", Enabled: true, TriggerType: TriggerManual,
				RunnerType: RunnerProgram, RunnerConfig: json.RawMessage(`{"command":"never-run"}`),
			})
			must.NoErr(t, err)
			_, err = m.UpdateJobPatch(j.ID, JobRequest{Labels: json.RawMessage(tc.labels)})
			must.NoErr(t, err)
			source := NewReader(m, "")
			item, err := source.inspectJob(t.Context(), j.ID)
			must.NoErr(t, err)
			page, _, err := source.inspectJobs(t.Context(), 10, 0)
			must.NoErr(t, err)
			if len(page) != 1 || page[0].CanControl != tc.reusable || item.CanControl != tc.reusable {
				t.Fatal("incorrect control eligibility")
			}
			_, err = m.control(t.Context(), controlRequest{ID: j.ID, Op: "run_now"})
			if tc.reusable {
				must.NoErr(t, err)
				return
			}
			if !errors.Is(err, errControlConflict) {
				t.Fatalf("assignment control: %v", err)
			}
			// The label was added after this snapshot. Enqueue must recheck it.
			if _, err = m.triggerJob(j, "run_now"); !errors.Is(err, errControlConflict) {
				t.Fatalf("stale assignment: %v", err)
			}
			// Native dispatch must still be able to start the original assignment.
			_, err = m.TriggerJob(j.ID)
			must.NoErr(t, err)
		})
	}
}

func TestControlPatchDistinguishesPausedAndFiredOnce(t *testing.T) {
	m := newJobsV2ManagerWithoutLoops(t)
	j, err := m.CreateJob(Job{
		Name: "later", Enabled: true, TriggerType: TriggerOnce,
		TriggerConfig: json.RawMessage(`{"run_at":"2090-01-01T00:00:00Z"}`),
		RunnerType:    RunnerProgram, RunnerConfig: json.RawMessage(`{"command":"never-run"}`),
	})
	must.NoErr(t, err)
	paused, err := m.UpdateJob(j.ID, Job{Enabled: false})
	must.NoErr(t, err)
	if paused.Enabled || paused.NextRunAt == nil || !paused.NextRunAt.Equal(*j.NextRunAt) {
		t.Fatal("paused one-off looks completed")
	}
	changed, err := m.UpdateJobPatch(j.ID, JobRequest{TriggerConfig: json.RawMessage(`{"run_at":"2091-01-01T00:00:00Z"}`)})
	must.NoErr(t, err)
	if changed.Enabled || changed.NextRunAt == nil || changed.NextRunAt.Year() != 2091 {
		t.Fatal("lost rescheduled one-off")
	}
	resumed, err := m.UpdateJob(j.ID, Job{Enabled: true})
	must.NoErr(t, err)
	must.NoErr(t, m.scheduleOne(resumed, *resumed.NextRunAt))
	fired, err := m.UpdateJobPatch(j.ID, JobRequest{TimeoutSeconds: 720})
	must.NoErr(t, err)
	if fired.Enabled || fired.NextRunAt != nil {
		t.Fatal("edit resurrected a fired one-off")
	}
}
