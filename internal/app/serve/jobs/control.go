package jobs

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
)

// An existing split-host reader grant must never turn into a writer on upgrade.
func remoteControls() bool { return os.Getenv("TERM_LLM_JOBS_CONTROL") == "1" }

type controlRequest struct {
	ID     string `json:"id"`
	Op     string `json:"op"`
	IfName string `json:"if_name,omitempty"`
}

// A receipt is intentionally smaller than either a job or a run. In particular,
// never pass through raw v2 responses containing configuration or output.
type controlReceipt struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
	RunID   string `json:"run_id,omitempty"`
}

type errActiveRun string

func (e errActiveRun) Error() string { return string(e) }
func (e errActiveRun) Unwrap() error { return errControlConflict }

var errControlConflict = errors.New("job changed or action not allowed")

// Control handles the owner Web route, or the scheduler route with a fixed ID.
func (s *HTTP) Control(w http.ResponseWriter, r *http.Request, id string) {
	var req controlRequest
	if !wire.DecodeOwnerPost(w, r, 8192, &req, "job control") {
		return
	}
	if !ValidReadID(req.ID) || (id != "" && id != req.ID) || r.URL.RawQuery != "" ||
		(req.Op != "pause" && req.Op != "resume" && req.Op != "run_now") {
		wire.WriteOpenAIError(w, 400, "invalid_request", "expected an exact job ID and pause, resume or run_now")
		return
	}
	var result controlReceipt
	var err error
	if s.jobsV2 != nil {
		result, err = s.jobsV2.control(r.Context(), req)
	} else if source := NewReader(nil); source != nil && remoteControls() && id == "" {
		result, err = source.forwardControl(r.Context(), req)
	} else {
		wire.WriteOpenAIError(w, 403, "permission_error", "remote job controls are not enabled")
		return
	}
	switch {
	case errors.Is(err, errControlConflict), errors.Is(err, readStatusError(http.StatusConflict)):
		wire.WriteOpenAIError(w, 409, "conflict", "job changed, busy or ineligible; refresh before continuing")
	case errors.Is(err, errUnsupportedEndpoint):
		wire.WriteOpenAIError(w, 501, "unsupported", "jobs server does not support controls")
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, ErrReadNotFound):
		wire.WriteOpenAIError(w, 404, "not_found", "job not found")
	case err != nil:
		wire.WriteOpenAIError(w, 503, "unavailable", "job action not confirmed; check history before retrying")
	default:
		wire.WriteJSON(w, 200, result)
	}
}

func (s *Reader) forwardControl(ctx context.Context, req controlRequest) (controlReceipt, error) {
	var result controlReceipt
	data, err := json.Marshal(req)
	if err != nil {
		return result, err
	}
	// One fixed endpoint. Never fall back to the unguarded legacy trigger, even
	// if the scheduler is old or its reply was lost after committing the action.
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+"/v2/jobs/"+req.ID+"/control", bytes.NewReader(data))
	if err != nil {
		return result, err
	}
	r.Header.Set("Content-Type", "application/json")
	if err = s.doJSON(r, 1024, &result); err != nil {
		return controlReceipt{}, err
	}
	if result.ID != req.ID || result.Enabled != (req.Op != "pause") ||
		(req.Op == "run_now" && !ValidReadID(result.RunID)) || (req.Op != "run_now" && result.RunID != "") {
		return controlReceipt{}, errors.New("invalid control receipt")
	}
	return result, nil
}

func (m *Manager) control(ctx context.Context, req controlRequest) (controlReceipt, error) {
	j, err := scanJobV2(m.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs_v2 WHERE id = ?`, req.ID))
	if err != nil {
		return controlReceipt{}, err
	}
	if (req.IfName != "" && j.Name != req.IfName) || (j.TriggerType != TriggerCron && j.TriggerType != TriggerManual) {
		return controlReceipt{}, errControlConflict
	}
	if req.Op == "run_now" {
		if !j.Enabled {
			return controlReceipt{}, errControlConflict
		}
		run, err := m.triggerJob(j, "run_now")
		return controlReceipt{ID: j.ID, Enabled: true, RunID: run.ID}, err
	}
	enable := req.Op == "resume"
	if (req.Op != "pause" && req.Op != "resume") || j.TriggerType != TriggerCron || j.Enabled == enable {
		return controlReceipt{}, errControlConflict
	}
	var next *time.Time
	if enable {
		next, err = computeNextRunAt(j, time.Now().UTC())
		if err != nil || next == nil {
			return controlReceipt{}, errControlConflict
		}
	}
	// Do not rewrite unrelated fields or resurrect an edited/one-shot schedule.
	res, err := m.db.ExecContext(ctx, `UPDATE jobs_v2 SET enabled=?, next_run_at=?, updated_at=CURRENT_TIMESTAMP
  WHERE id=? AND name=? AND enabled=? AND trigger_type='cron' AND trigger_config=? AND COALESCE(schedule_timezone,'')=?`, boolToInt(enable), next, j.ID, j.Name, boolToInt(j.Enabled), string(j.TriggerConfig), j.ScheduleTimezone)
	if err != nil {
		return controlReceipt{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return controlReceipt{}, err
	}
	if n != 1 {
		return controlReceipt{}, errControlConflict
	}
	m.notifyScheduler()
	return controlReceipt{ID: j.ID, Enabled: enable}, nil
}
