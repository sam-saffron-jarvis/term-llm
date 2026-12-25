package session

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session/promptwindowdb"
	"github.com/term-llm/term-llm/internal/sqliteutil"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestPromptWindowMigrationV85(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	store := openTestStore(t, path)

	freshSig, err := sqliteutil.SchemaSignature(ctx, store.db)
	must.NoErr(t, err)
	sess := &Session{ID: NewID(), Provider: "mock", Model: "m", Mode: ModeChat, Tools: "read_file"}
	must.NoErr(t, store.Create(ctx, sess))
	must.NoErr(t, store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.SystemText("legacy prompt"), 0)))

	// Synthetic v84 fixture: v85 adds only session_prompt_window without backfill.
	must.NoErr(t, must.ErrOf(store.db.Exec(`DROP TABLE session_prompt_window; UPDATE schema_version SET version = 84`)))

	// Read-only open on v84 must not migrate and must degrade cleanly.
	ro, err := NewSQLiteStore(Config{Enabled: true, Path: path, ReadOnly: true})
	must.NoErr(t, err)
	if SupportsPromptWindow(ro) {
		t.Fatal("read-only v84 store reported writable prompt window support")
	}
	if got, err := ro.LoadPromptWindow(ctx, sess.ID); err != nil || got.State != PromptWindowNone {
		t.Fatalf("read-only v84 LoadPromptWindow = %+v, %v", got, err)
	}
	_ = ro.Close()

	// Failed v85 migration rolls back atomically and leaves version at 84.
	must.NoErr(t, must.ErrOf(store.db.Exec(`CREATE TRIGGER fail_v85 BEFORE UPDATE OF version ON schema_version WHEN NEW.version = 85
		BEGIN SELECT RAISE(ABORT, 'injected v85 failure'); END`)))
	if err := initSchema(store.db); err == nil {
		t.Fatal("expected v85 migration failure")
	}
	var version int
	if err := store.db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != 84 {
		t.Fatalf("version after failed v85 = %d, %v", version, err)
	}
	var exists int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='session_prompt_window'`).Scan(&exists); err != nil || exists != 0 {
		t.Fatalf("session_prompt_window survived rollback: %d, %v", exists, err)
	}

	// Retry succeeds and matches fresh schema signature without backfilling rows.
	must.NoErr(t, must.ErrOf(store.db.Exec(`DROP TRIGGER fail_v85`)))
	must.NoErr(t, initSchema(store.db), "retry v85 migration")
	upgradedSig, err := sqliteutil.SchemaSignature(ctx, store.db)
	must.NoErr(t, err)
	if !reflect.DeepEqual(freshSig, upgradedSig) {
		t.Fatalf("upgraded v85 schema differs:\nfresh:    %v\nupgraded: %v", freshSig, upgradedSig)
	}
	var rowCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM session_prompt_window`).Scan(&rowCount); err != nil || rowCount != 0 {
		t.Fatalf("v85 must not bulk backfill: count=%d err=%v", rowCount, err)
	}
	gotSess, err := store.Get(ctx, sess.ID)
	if err != nil || gotSess == nil || gotSess.Tools != "read_file" {
		t.Fatalf("existing session lost after migration: %+v %v", gotSess, err)
	}
}

func TestPromptWindowStatesLegacySeedingAndStaleUpdateProtection(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	binding := NormalizePromptWindowBinding("ada", "/workspace/repo")

	t.Run("legacy uncompacted seeds once and preserves provider state", func(t *testing.T) {
		sess := &Session{ID: NewID(), Agent: "ada", CWD: "/workspace/repo", Tools: "read_file"}
		must.NoErr(t, store.Create(ctx, sess))
		must.NoErr(t, store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.SystemText("legacy v1"), 0)))
		must.NoErr(t, store.SaveProviderState(ctx, sess.ID, "mock", []byte("state-1")))
		beforeRev, _ := store.TranscriptRev(ctx, sess.ID)

		win, hit, err := store.ResolveOrSeedPromptWindow(ctx, sess.ID, binding)
		if err != nil || !hit || win.State != PromptWindowPinned || win.Prompt != "legacy v1" {
			t.Fatalf("seed legacy = %+v hit=%v err=%v", win, hit, err)
		}
		refreshCtx := WithPromptWindowRefreshCommit(ctx, binding, false)
		res, err := store.RefreshSessionInputs(refreshCtx, sess.ID, win.Prompt, "read_file", func(a, b string) bool { return a == b })
		if err != nil || res.Changed() {
			t.Fatalf("no-op refresh changed state: %+v err=%v", res, err)
		}
		afterRev, _ := store.TranscriptRev(ctx, sess.ID)
		if afterRev != beforeRev {
			t.Fatalf("no-op bumped transcript_rev: %d -> %d", beforeRev, afterRev)
		}
		blob, err := store.LoadProviderState(ctx, sess.ID, "mock")
		if err != nil || string(blob) != "state-1" {
			t.Fatalf("no-op cleared provider state: %q %v", blob, err)
		}
		// Binding mismatch misses without overwriting pinned row.
		if _, hit, err := store.ResolveOrSeedPromptWindow(ctx, sess.ID, NormalizePromptWindowBinding("ada", "/other/dir")); err != nil || hit {
			t.Fatalf("different dir unexpectedly matched: hit=%v err=%v", hit, err)
		}
		if _, hit, err := store.ResolveOrSeedPromptWindow(ctx, sess.ID, NormalizePromptWindowBinding("other", "/workspace/repo")); err != nil || hit {
			t.Fatalf("different agent unexpectedly matched: hit=%v err=%v", hit, err)
		}
		// Stale session.Update must never clobber session_prompt_window.
		stale := *sess
		stale.Summary = "stale update"
		must.NoErr(t, store.Update(ctx, &stale))
		loaded, err := store.LoadPromptWindow(ctx, sess.ID)
		if err != nil || loaded.State != PromptWindowPinned || loaded.Prompt != "legacy v1" || loaded.Agent != "ada" {
			t.Fatalf("stale Update clobbered prompt window: %+v %v", loaded, err)
		}
	})

	t.Run("explicit replacement without a leading row drops only stale checkpoints", func(t *testing.T) {
		sess := &Session{ID: NewID()}
		must.NoErr(t, store.Create(ctx, sess))
		pin := func(prompt string) {
			t.Helper()
			must.NoErr(t, must.ErrOf(store.PinPromptWindow(ctx, sess.ID, prompt, binding, true)))
		}
		pin("")
		must.NoErr(t, store.SaveProviderState(ctx, sess.ID, "mock", []byte("resume")))
		pin("")
		if state, err := store.LoadProviderState(ctx, sess.ID, "mock"); err != nil || string(state) != "resume" {
			t.Fatalf("unchanged pin lost state: %q %v", state, err)
		}
		pin("new")
		if state, err := store.LoadProviderState(ctx, sess.ID, "mock"); err != nil || len(state) != 0 {
			t.Fatalf("new pin retained stale state: %q %v", state, err)
		}
	})

	t.Run("legacy compacted stripped leading system falls back to seq 0", func(t *testing.T) {
		sess := &Session{ID: NewID(), Agent: "ada", CWD: "/workspace/repo"}
		must.NoErr(t, store.Create(ctx, sess))
		must.NoErr(t, store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.SystemText("archived legacy prompt"), 0)))
		must.NoErr(t, store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.UserText("u1"), 1)))
		must.NoErr(t, store.CompactMessages(ctx, sess.ID, []Message{*NewMessage(sess.ID, core.UserText("[Context Compaction]\nsummary"), -1)}))
		win, hit, err := store.ResolveOrSeedPromptWindow(ctx, sess.ID, binding)
		if err != nil || !hit || win.Prompt != "archived legacy prompt" {
			t.Fatalf("legacy compacted seed = %+v hit=%v err=%v", win, hit, err)
		}
	})

	t.Run("legacy compacted with active system prefers active start", func(t *testing.T) {
		sess := &Session{ID: NewID(), Agent: "ada", CWD: "/workspace/repo"}
		must.NoErr(t, store.Create(ctx, sess))
		must.NoErr(t, store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.SystemText("older prompt"), 0)))
		must.NoErr(t, store.CompactMessages(ctx, sess.ID, []Message{
			*NewMessage(sess.ID, core.SystemText("compacted active prompt"), -1),
			*NewMessage(sess.ID, core.UserText("summary"), -1),
		}))
		win, hit, err := store.ResolveOrSeedPromptWindow(ctx, sess.ID, binding)
		if err != nil || !hit || win.Prompt != "compacted active prompt" {
			t.Fatalf("legacy compacted active seed = %+v hit=%v err=%v", win, hit, err)
		}
	})

	t.Run("legacy without leading system ignores mid-turn system", func(t *testing.T) {
		sess := &Session{ID: NewID(), Agent: "ada", CWD: "/workspace/repo"}
		must.NoErr(t, store.Create(ctx, sess))
		must.NoErr(t, store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.UserText("hello"), 0)))
		must.NoErr(t, store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.SystemText("mid-turn"), 1)))
		win, hit, err := store.ResolveOrSeedPromptWindow(ctx, sess.ID, binding)
		if err != nil || hit || win.State != PromptWindowNone {
			t.Fatalf("unexpected seed from mid-turn system: %+v hit=%v err=%v", win, hit, err)
		}
	})

	t.Run("invalidated never resurrects old leading system", func(t *testing.T) {
		sess := &Session{ID: NewID(), Agent: "ada", CWD: "/workspace/repo"}
		must.NoErr(t, store.Create(ctx, sess))
		must.NoErr(t, store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.SystemText("old pre-rebind"), 0)))
		must.NoErr(t, store.InvalidatePromptWindow(ctx, sess.ID))
		win, hit, err := store.ResolveOrSeedPromptWindow(ctx, sess.ID, binding)
		if err != nil || hit || win.State != PromptWindowInvalidated {
			t.Fatalf("invalidated resurrected old system: %+v hit=%v err=%v", win, hit, err)
		}
	})

	t.Run("pinned empty and whitespace preserve exact bytes", func(t *testing.T) {
		for _, want := range []string{"", "   \n\t "} {
			sess := &Session{ID: NewID(), Agent: "ada", CWD: "/workspace/repo"}
			must.NoErr(t, store.Create(ctx, sess))
			must.NoErr(t, must.ErrOf(store.PinPromptWindow(ctx, sess.ID, want, binding, true)))
			win, hit, err := store.ResolveOrSeedPromptWindow(ctx, sess.ID, binding)
			if err != nil || !hit || win.State != PromptWindowPinned || win.Prompt != want {
				t.Fatalf("pinned %q -> %+v hit=%v err=%v", want, win, hit, err)
			}
		}
	})
}

func TestPromptWindowBranchInheritanceAndCompactionTransaction(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	binding := NormalizePromptWindowBinding("ada", "/workspace/repo")
	for _, tc := range []struct {
		name  string
		state promptwindowdb.State
		text  string
	}{
		{"pinned text", PromptWindowPinned, "exact prompt\nline 2"},
		{"pinned empty", PromptWindowPinned, ""},
		{"pinned whitespace", PromptWindowPinned, "  \t\n"},
		{"invalidated", PromptWindowInvalidated, ""},
	} {
		t.Run("branch/"+tc.name, func(t *testing.T) {
			src := &Session{ID: NewID(), Agent: "ada", CWD: "/workspace/repo"}
			must.NoErr(t, store.Create(ctx, src))
			anchor := NewMessage(src.ID, core.UserText("branch here"), 0)
			must.NoErr(t, store.AddMessage(ctx, src.ID, anchor))
			if tc.state == PromptWindowInvalidated {
				must.NoErr(t, store.InvalidatePromptWindow(ctx, src.ID))
			} else {
				must.NoErr(t, must.ErrOf(store.PinPromptWindow(ctx, src.ID, tc.text, binding, true)))
			}
			br, err := store.CreateBranch(ctx, src.ID, CreateBranchOptions{AnchorMessageID: anchor.ID})
			must.NoErr(t, err)
			got, err := store.LoadPromptWindow(ctx, br.Session.ID)
			must.NoErr(t, err)
			if got.State != tc.state || got.Prompt != tc.text {
				t.Fatalf("branch prompt window = %+v, want state=%q prompt=%q", got, tc.state, tc.text)
			}
			if tc.state == PromptWindowPinned && !got.Matches(binding) {
				t.Fatalf("branch lost binding: %+v", got)
			}
		})
	}

	// Compaction commits new prompt window in the same transaction, and rolls back together on failure.
	sess := &Session{ID: NewID(), Agent: "ada", CWD: "/workspace/repo"}
	must.NoErr(t, store.Create(ctx, sess))
	must.NoErr(t, must.ErrOf(store.PinPromptWindow(ctx, sess.ID, "OLD_WINDOW", binding, true)))
	must.NoErr(t, store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, core.UserText("turn 1"), 0)))

	// Inject a trigger failure after boundary advance so the whole transaction must roll back.
	must.NoErr(t, must.ErrOf(store.db.Exec(`CREATE TRIGGER fail_compact_pin BEFORE UPDATE ON session_prompt_window
		BEGIN SELECT RAISE(ABORT, 'fail pin'); END`)))
	compactCtx := WithCompactionPromptWindow(ctx, store, "NEW_WINDOW", binding)
	if err := store.CompactMessagesWithCacheRoutingID(compactCtx, sess.ID, []Message{*NewMessage(sess.ID, core.UserText("summary"), -1)}, "route-1"); err == nil {
		t.Fatal("expected atomic rollback when prompt pin failed")
	}
	afterFail, _ := store.Get(ctx, sess.ID)
	if afterFail.CompactionCount != 0 || afterFail.CompactionSeq != -1 {
		t.Fatalf("compaction boundary leaked after pin rollback: %+v", afterFail)
	}
	winAfterFail, _ := store.LoadPromptWindow(ctx, sess.ID)
	if winAfterFail.Prompt != "OLD_WINDOW" {
		t.Fatalf("prompt window changed despite rollback: %+v", winAfterFail)
	}

	// Remove trigger; compaction and prompt window now commit atomically together.
	must.NoErr(t, must.ErrOf(store.db.Exec(`DROP TRIGGER fail_compact_pin`)))
	must.NoErr(t, store.CompactMessagesWithCacheRoutingID(compactCtx, sess.ID, []Message{*NewMessage(sess.ID, core.UserText("summary"), -1)}, "route-2"), "CompactMessagesWithCacheRoutingID")
	afterOK, _ := store.Get(ctx, sess.ID)
	winAfterOK, _ := store.LoadPromptWindow(ctx, sess.ID)
	if afterOK.CompactionCount != 1 || winAfterOK.Prompt != "NEW_WINDOW" || !winAfterOK.Matches(binding) {
		t.Fatalf("atomic compaction commit mismatch: sess=%+v win=%+v", afterOK, winAfterOK)
	}
}

func TestPromptWindowConcurrentCAS(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	sess := &Session{ID: NewID(), Agent: "ada", CWD: "/workspace/repo"}
	must.NoErr(t, store.Create(ctx, sess))
	must.NoErr(t, store.InvalidatePromptWindow(ctx, sess.ID))
	binding := NormalizePromptWindowBinding("ada", "/workspace/repo")

	const workers = 6
	start := make(chan struct{})
	results := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			candidate := "candidate-" + string(rune('A'+idx))
			refreshCtx := WithPromptWindowRefreshCommit(ctx, binding, false)
			res, err := store.RefreshSessionInputs(refreshCtx, sess.ID, candidate, "", nil)
			results[idx] = res.Prompt
			errs[idx] = err
		}(i)
	}
	close(start)
	wg.Wait()

	finalWin, err := store.LoadPromptWindow(ctx, sess.ID)
	if err != nil || finalWin.State != PromptWindowPinned || finalWin.Prompt == "" {
		t.Fatalf("final window = %+v err=%v", finalWin, err)
	}
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d err = %v", i, errs[i])
		}
		if results[i] != finalWin.Prompt {
			t.Fatalf("worker %d saw %q, want single CAS winner %q", i, results[i], finalWin.Prompt)
		}
	}
	if _, err := store.PinPromptWindow(ctx, "nonexistent", "x", binding, true); !errors.Is(err, ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing session pin err = %v, want ErrNotFound", err)
	}
}
