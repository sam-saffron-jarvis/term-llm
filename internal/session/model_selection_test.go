package session

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/sqliteutil"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestLastModelSelectionMigrationV78(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	store := openTestStore(t, path)
	meta := &Session{Provider: "ChatGPT", Model: "gpt-6.2-sol-high-ultrafast"}
	must.NoErr(t, store.Create(ctx, meta))
	fresh, err := sqliteutil.SchemaSignature(ctx, store.db)
	must.NoErr(t, err)
	// Synthetic v77 fixture: v78 only adds a column; reverse that exact DDL.
	must.NoErr(t, must.ErrOf(store.db.Exec(`ALTER TABLE sessions DROP COLUMN last_model_selection;
		UPDATE schema_version SET version = 77;
		CREATE TRIGGER fail_v78 BEFORE UPDATE OF version ON schema_version WHEN NEW.version = 78
		BEGIN SELECT RAISE(ABORT, 'injected v78 marker failure'); END`)))
	ro, err := NewSQLiteStore(Config{Path: path, ReadOnly: true})
	must.NoErr(t, err)
	assertLegacyModelSelection(t, ro, meta)
	must.NoErr(t, ro.Close())
	if err := initSchema(store.db); err == nil || !strings.Contains(err.Error(), "injected v78 marker failure") {
		t.Fatalf("migration error = %v", err)
	}
	var version int
	if err := store.db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != 77 {
		t.Fatalf("rollback marker = %d: %v", version, err)
	}
	if exists, err := sqliteutil.ColumnExists(store.db, "sessions", "last_model_selection"); err != nil || exists {
		t.Fatalf("rollback left column = %v: %v", exists, err)
	}
	must.NoErr(t, must.ErrOf(store.db.Exec(`DROP TRIGGER fail_v78`)))
	must.NoErr(t, initSchema(store.db))
	assertLegacyModelSelection(t, store, meta)
	upgraded, err := sqliteutil.SchemaSignature(ctx, store.db)
	if err != nil || !reflect.DeepEqual(fresh, upgraded) {
		t.Fatalf("fresh and upgraded schema differ: %v", err)
	}
}

func assertLegacyModelSelection(t *testing.T, store *SQLiteStore, want *Session) {
	t.Helper()
	got, err := store.Get(t.Context(), want.ID)
	if err != nil || got == nil || got.Model != want.Model || got.LastModelSelection != nil {
		t.Fatalf("legacy session = %+v: %v", got, err)
	}
}

func TestRecordLastModelSelection(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t)
	meta := &Session{ProviderKey: "chatgpt", Model: "gpt-6.2-sol-high-ultrafast"}
	must.NoErr(t, store.Create(ctx, meta))
	recordCtx := WithModelSelectionRecording(ctx, store, meta.ID)
	for _, tier := range []string{core.ServiceTierUltrafast, core.ServiceTierFast, ""} {
		want := core.ModelSelection{Model: "gpt-6.2-sol", Effort: "high", ServiceTier: tier}
		stream, err := core.StreamWithModelSelection(nil, want, nil)
		must.NoErr(t, err)
		core.ObserveStreamModelSelection(recordCtx, meta.ID, stream)
		must.NoErr(t, store.Update(ctx, meta))
		got, err := store.Get(ctx, meta.ID)
		if err != nil || got.LastModelSelection == nil || *got.LastModelSelection != want {
			t.Fatalf("last selection = %+v, want %+v: %v", got.LastModelSelection, want, err)
		}
	}
	meta.Model = "other"
	must.NoErr(t, store.Update(ctx, meta))
	assertLegacyModelSelection(t, store, meta)
}

func TestRecordLastModelSelectionHonorsLease(t *testing.T) {
	store, ctx, id := newAttentionTestStore(t)
	lease := admitAttentionRun(t, store, ctx, id, "resp_speed", "owner", 0)
	fenced := WithResponseRunFence(ctx, ResponseRunFence{ResponseID: lease.ResponseID, OwnerInstanceID: "owner", FencingToken: lease.FencingToken})
	record := WithModelSelectionRecording(fenced, store, id)
	fast, _ := core.StreamWithModelSelection(nil, core.ModelSelection{Model: "model", ServiceTier: core.ServiceTierFast}, nil)
	core.ObserveStreamModelSelection(record, id, fast)
	must.NoErr(t, must.ErrOf(store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: lease.ResponseID, OwnerInstanceID: "owner", FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted})))
	standard, _ := core.StreamWithModelSelection(nil, core.ModelSelection{Model: "model"}, nil)
	core.ObserveStreamModelSelection(record, id, standard)
	got, err := store.Get(ctx, id)
	if err != nil || got == nil || got.LastModelSelection == nil || got.LastModelSelection.ServiceTier != core.ServiceTierFast {
		t.Fatalf("late owner changed selection: %+v, %v", got, err)
	}
}
