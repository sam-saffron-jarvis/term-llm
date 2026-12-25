package session

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// Provider checkpoints describe the transcript they were saved with. Engine
// records say what was sent before each message, which outlives changes to it.
func TestEngineRecordsOutliveTranscriptChanges(t *testing.T) {
	ctx := t.Context()
	store, _ := newUndoRedoSQLiteStore(t)
	t.Cleanup(func() { _ = store.Close() })
	source := &Session{ID: "records", Tools: "saved", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, source))
	for i, message := range []core.Message{core.UserText("first"), core.AssistantText("one"), core.UserText("second"), core.AssistantText("two")} {
		addUndoRedoMessage(t, store, source.ID, message, time.Unix(int64(i), 0))
	}
	records := EngineRecords(NewLoggingStore(store, nil))
	must.NoErr(t, records.SaveSessionRecord(ctx, source.ID, "test", []byte("old")))
	must.NoErr(t, records.SaveSessionRecord(ctx, source.ID, "test", []byte("record")))
	check := func(step, id string) {
		t.Helper()
		if record, err := records.LoadSessionRecord(ctx, id, "test"); err != nil || string(record) != "record" {
			t.Fatalf("%s: record = %q, %v", step, record, err)
		}
	}
	for _, change := range []struct {
		name  string
		apply func() error
	}{
		{"undo", func() error { applyUndoRedo(t, store, source.ID, false); return nil }},
		{"redo", func() error { applyUndoRedo(t, store, source.ID, true); return nil }},
		{"tool refresh", func() error {
			_, err := store.RefreshSessionInputs(ctx, source.ID, "", "new", nil)
			return err
		}},
		{"compaction", func() error {
			sess, err := store.Get(ctx, source.ID)
			if err == nil {
				_, _, _, err = ApplyCompaction(ctx, store, sess, nil, &engine.CompactionResult{NewMessages: []core.Message{core.UserText("summary")}})
			}
			return err
		}},
	} {
		must.NoErr(t, store.SaveProviderState(ctx, source.ID, "provider", []byte("checkpoint")))
		if err := change.apply(); err != nil {
			t.Fatalf("%s: %v", change.name, err)
		}
		if state, err := store.LoadProviderState(ctx, source.ID, "provider"); err != nil || len(state) != 0 {
			t.Fatalf("%s kept the provider checkpoint %q, %v", change.name, state, err)
		}
		check(change.name, source.ID)
	}

	branch, err := store.CreateBranch(ctx, source.ID, CreateBranchOptions{})
	must.NoErr(t, err)
	check("branch", branch.Session.ID)
	must.NoErr(t, store.Delete(ctx, source.ID))
	check("branch of a deleted session", branch.Session.ID)
	if record, err := records.LoadSessionRecord(ctx, source.ID, "test"); err != nil || len(record) != 0 {
		t.Fatalf("deleted session kept its record %q, %v", record, err)
	}
	if err := records.SaveSessionRecord(ctx, source.ID, "test", []byte("record")); err == nil {
		t.Fatal("saved a record for a session that doesn't exist")
	}
}

func TestEngineRecordsNeedWritableStorage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	for _, readOnly := range []bool{false, true} {
		store, err := NewSQLiteStore(Config{Enabled: true, Path: path, ReadOnly: readOnly})
		must.NoErr(t, err)
		t.Cleanup(func() { _ = store.Close() })
		if got := EngineRecords(store) != nil; got == readOnly {
			t.Fatalf("read-only %t: has records = %t", readOnly, got)
		}
	}
	if EngineRecords(nil) != nil || EngineRecords(NewLoggingStore(nil, nil)) != nil {
		t.Fatal("no storage has records")
	}
}
