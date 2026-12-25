package engine

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/codemode"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session/codecelldb"
	_ "github.com/term-llm/term-llm/internal/sqlitedriver"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// forcedCellIDs substitutes deterministic candidates while running the real retry loop.
func forcedCellIDs(t *testing.T, e *Engine, next func() string) {
	t.Helper()
	e.codeModeSessions.mintID = func(reserve func(string) (bool, error)) (string, error) {
		var id string
		_, err := codemode.MintCellID(func(string) (bool, error) {
			id = next()
			return reserve(id)
		})
		if err != nil {
			return "", err
		}
		return id, nil
	}
}

func TestCodeModeCellIDFallbackAndExhaustion(t *testing.T) {
	for name, reserver := range map[string]core.CodeModeCellIDReserver{
		"no store": nil,
		"missing session": func(context.Context, string, string) (bool, error) {
			return false, core.ErrCodeModeCellSessionMissing
		},
		"store error": func(context.Context, string, string) (bool, error) {
			return false, errors.New("injected store failure")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCodeEngine()
			t.Cleanup(e.CloseCodeMode)
			e.SetCodeModeCellIDReserver(reserver)
			var draws int
			forcedCellIDs(t, e, func() string { draws++; return "s3k9x" })
			ctx := asyncCodeContext("one", "spawn")
			spawn := func(ctx context.Context) (core.CodeModeCallResult, error) {
				return e.ExecCodeMode(ctx, `return 1`, time.Second, 0)
			}
			if result, err := spawn(ctx); err != nil || result.CellID != "s3k9x" || result.IsError {
				t.Fatalf("first spawn: %+v, %v", result, err)
			}
			e.InterruptCodeModeSession("one") // Discarding cells must not release the ID.
			if result, err := spawn(ctx); err != nil || result.ErrorCode != "cell_id_unavailable" || !result.IsError || draws != 9 {
				t.Fatalf("exhausted after %d total draws: %+v, %v", draws, result, err)
			}
			if result, err := spawn(asyncCodeContext("other", "spawn")); err != nil || result.CellID != "s3k9x" || result.IsError {
				t.Fatalf("another session could not reuse the spelling: %+v, %v", result, err)
			}
		})
	}
}

func TestCodeModeCellIDReservationSurvivesRequestCancellation(t *testing.T) {
	e := newCodeEngine()
	t.Cleanup(e.CloseCodeMode)
	var reserved bool
	e.SetCodeModeCellIDReserver(func(ctx context.Context, sessionID, cellID string) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if sessionID != "detached" || core.CallIDFromContext(ctx) != "spawn" {
			t.Fatalf("reservation lost request values: session=%q, call=%q", sessionID, core.CallIDFromContext(ctx))
		}
		reserved = true
		return true, nil
	})
	ctx, cancel := context.WithCancel(asyncCodeContext("detached", "spawn"))
	cancel()
	result, err := e.ExecCodeMode(ctx, `return 1`, 0, 0)
	if err != nil || result.IsError || result.CellID == "" || !reserved {
		t.Fatalf("cell started without a durable reservation: %+v, reserved=%t, err=%v", result, reserved, err)
	}
}

type codeCellDebugLogger struct {
	DebugLogger
	names []string
}

func (l *codeCellDebugLogger) LogDiagnostic(name string, _ map[string]any) {
	l.names = append(l.names, name)
}

func TestCodeModeCellIDReservationErrorUsesDebugLogger(t *testing.T) {
	e := newCodeEngine()
	t.Cleanup(e.CloseCodeMode)
	logger := &codeCellDebugLogger{}
	e.SetDebugLogger(logger)
	ctx := asyncCodeContext("test", "spawn")
	for _, err := range []error{core.ErrCodeModeCellSessionMissing, errors.New("injected reservation error")} {
		e.SetCodeModeCellIDReserver(func(context.Context, string, string) (bool, error) { return false, err })
		must.NoErr(t, must.ErrOf(e.codeModeSessions.mintCellID(ctx, "test")))
	}
	if len(logger.names) != 1 || logger.names[0] != "code_mode_cell_id_reservation_failed" {
		t.Fatalf("expected only real reservation failure in debug log: %v", logger.names)
	}
}

func TestCodeModeCellIDAfterEngineReplacementAndDBReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	open := func() *sql.DB {
		db, err := sql.Open("sqlite", path)
		must.NoErr(t, err)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	db := open()
	must.NoErr(t, must.ErrOf(db.Exec(`CREATE TABLE sessions (id TEXT PRIMARY KEY); INSERT INTO sessions VALUES ('session');`+codecelldb.SchemaV82)))
	ctx := asyncCodeContext("session", "spawn")
	spawn := func(db *sql.DB, candidates ...string) core.CodeModeCallResult {
		t.Helper()
		e := newCodeEngine()
		defer e.CloseCodeMode()
		e.SetCodeModeCellIDReserver(func(ctx context.Context, sessionID, cellID string) (bool, error) {
			return codecelldb.Reserve(ctx, db, sessionID, cellID)
		})
		index := 0
		forcedCellIDs(t, e, func() string { id := candidates[index]; index++; return id })
		result, err := e.ExecCodeMode(ctx, `return 1`, time.Second, 0)
		if err != nil || result.IsError || result.CellID != candidates[len(candidates)-1] || index != len(candidates) {
			t.Fatalf("spawn with %v: %+v, %v, draws=%d", candidates, result, err, index)
		}
		return result
	}
	spawn(db, "s0001")
	spawn(db, "s0001", "s0002")
	must.NoErr(t, db.Close())
	spawn(open(), "s0001", "s0002", "s0003")
}

func TestCodeModeCellReceiptsAreSessionScoped(t *testing.T) {
	e := newCodeEngine()
	t.Cleanup(e.CloseCodeMode)
	forcedCellIDs(t, e, func() string { return "s3k9x" })
	a := asyncCodeContext("a", "tool-a")
	b := asyncCodeContext("b", "tool-b")
	controller := &codeModeController{engine: e}
	check := func(result core.CodeModeCallResult, err error, status, label string) {
		t.Helper()
		envelope := core.CodeModeEnvelopeFor(result, "tool")
		if err != nil || envelope.CellID != "s3k9x" || envelope.Status != status || envelope.Label != label {
			t.Fatalf("want %s %q: %+v, err = %v", status, label, envelope, err)
		}
	}
	for _, tc := range []struct {
		ctx   context.Context
		label string
	}{{a, "First script"}, {b, "Second script"}} {
		spawn, err := controller.ExecCodeMode(tc.ctx, `for (;;) await sleep(1000)`, tc.label, 0, 0)
		check(spawn, err, "running", tc.label)
		summaries := e.CodeModeCells(core.SessionIDFromContext(tc.ctx))
		if len(summaries) != 1 || summaries[0].CellID != spawn.CellID || summaries[0].Label != tc.label || !summaries[0].Live {
			t.Fatalf("wrong roster: %+v", summaries)
		}
		// The web correlates a live cell with its own call before the receipt is recorded.
		if want := core.CallIDFromContext(tc.ctx); summaries[0].SpawnToolCallID != want {
			t.Fatalf("spawn call = %q, want %q", summaries[0].SpawnToolCallID, want)
		}
		roster := core.CodeModeRoster(summaries)
		if strings.Contains(roster, tc.label) || !strings.Contains(roster, "s3k9x") {
			t.Fatalf("wrong model-facing roster: %s", roster)
		}
	}
	result, err := e.CancelCodeMode(a, "s3k9x")
	check(result, err, "cancelled", "First script")
	result, err = e.WaitCodeMode(b, "s3k9x", 0, 0)
	check(result, err, "running", "Second script")
	result, err = e.WaitCodeMode(a, "s3k9x", 0, 0)
	check(result, err, "cancelled", "First script")
	for _, id := range []string{"s0000", "cm_call_LEGACY"} {
		wait, waitErr := e.WaitCodeMode(a, id, 0, 0)
		stop, stopErr := e.CancelCodeMode(a, id)
		if waitErr != nil || stopErr != nil || wait.Status != "unknown" || stop.Status != "unknown" || wait.CellID != id || stop.CellID != id || wait.Label != "" || stop.Label != "" {
			t.Fatalf("unknown %s: wait=%+v (%v) cancel=%+v (%v)", id, wait, waitErr, stop, stopErr)
		}
	}
}

func TestCodeModeLabelConsumesObservationBudget(t *testing.T) {
	const limit = 800
	e := newCodeEngine()
	t.Cleanup(e.CloseCodeMode)
	e.maxToolOutputChars = limit
	ctx := asyncCodeContext("budget", "outer")
	controller := &codeModeController{engine: e}
	plain, err := controller.ExecCodeMode(ctx, `return 'x'.repeat(1000)`, "", time.Second, 0)
	if err != nil || plain.IsError {
		t.Fatalf("unlabelled spawn: %+v, %v", plain, err)
	}
	label := strings.Repeat("界", 76)
	named, err := controller.ExecCodeMode(ctx, `return 'x'.repeat(1000)`, label, time.Second, 0)
	if err != nil || named.IsError || len(partsText(plain))-len(partsText(named)) < len(label) || partsText(named) == "" || named.Label != label || !named.HasMoreOutput {
		t.Fatalf("label did not consume observation budget: unlabelled=%+v, labelled=%+v (%v)", plain, named, err)
	}
}
