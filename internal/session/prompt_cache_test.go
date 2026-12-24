package session

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/sqliteutil"
)

func newPromptCacheStore(t *testing.T, ids ...string) (*SQLiteStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := NewSQLiteStore(Config{Enabled: true, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for _, id := range ids {
		if err := store.Create(t.Context(), &Session{ID: id, Provider: "anthropic", Model: "claude-opus-5-6"}); err != nil {
			t.Fatal(err)
		}
	}
	return store, path
}

func TestPromptCacheRecordsPausesAndMode(t *testing.T) {
	store, _ := newPromptCacheStore(t, "chat")
	cache := PromptCache(NewLoggingStore(store, nil))
	ctx := t.Context()
	at := time.UnixMilli(1_000_000)

	for _, step := range []struct {
		after  time.Duration
		paused bool
	}{{0, false}, {5 * time.Minute, false}, {5*time.Minute + time.Second, true}, {time.Second, true}} {
		at = at.Add(step.after)
		state, err := cache.RecordRequest(ctx, "chat", at)
		if err != nil || state.Paused != step.paused || !state.LastRequest.Equal(at) {
			t.Fatalf("after %v: state=%+v err=%v, want paused=%v", step.after, state, err, step.paused)
		}
	}
	if err := cache.SetMode(ctx, "chat", "1h", false); err != nil {
		t.Fatal(err)
	}
	state, err := cache.Load(ctx, "chat")
	if err != nil || state.Mode != "1h" || state.Paused || !state.LastRequest.Equal(at) {
		t.Fatalf("state=%+v err=%v", state, err)
	}
	if err := cache.SetMode(ctx, "missing", "1h", false); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing session error = %v", err)
	}
	if err := store.Delete(ctx, "chat"); err != nil {
		t.Fatal(err)
	}
	if state, err := cache.Load(ctx, "chat"); err != nil || state.Mode != "" {
		t.Fatalf("setting outlived its session: %+v %v", state, err)
	}
	if PromptCache(&NoopStore{}) != nil {
		t.Fatal("a store without persistence offered settings")
	}
}

func TestBranchInheritsPromptCacheSetting(t *testing.T) {
	store, _ := newPromptCacheStore(t, "source")
	ctx := t.Context()
	message := NewMessage("source", core.UserText("hello"), -1)
	if err := store.AddMessage(ctx, "source", message); err != nil {
		t.Fatal(err)
	}
	if err := PromptCache(store).SetMode(ctx, "source", "1h", true); err != nil {
		t.Fatal(err)
	}
	branch, err := store.CreateBranch(ctx, "source", CreateBranchOptions{AnchorMessageID: message.ID})
	if err != nil {
		t.Fatal(err)
	}
	state, err := PromptCache(store).Load(ctx, branch.Session.ID)
	if err != nil || state.Mode != "1h" || !state.Paused {
		t.Fatalf("branch state=%+v err=%v", state, err)
	}
}

// downgradeToV82 rebuilds the schema as it was before v83.
func downgradeToV82(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`DROP TABLE IF EXISTS session_prompt_window;
		DROP TABLE session_prompt_cache;
		ALTER TABLE session_model_usage DROP COLUMN cache_write_1h_tokens;
		ALTER TABLE session_model_usage DROP COLUMN web_search_requests;
		UPDATE schema_version SET version = 82`); err != nil {
		t.Fatal(err)
	}
}

func TestPromptCacheMigrationV83(t *testing.T) {
	store, path := newPromptCacheStore(t, "chat")
	ctx := context.Background()
	fresh, err := sqliteutil.SchemaSignature(ctx, store.db)
	if err != nil {
		t.Fatal(err)
	}
	usage := NewModelUsage("claude-opus-5-6", ModelUsageMain, core.Usage{InputTokens: 1, CacheWriteTokens: 40}, 1, 0)
	if err := store.RecordModelUsage(ctx, "chat", usage); err != nil {
		t.Fatal(err)
	}
	downgradeToV82(t, store.db)

	// A read-only connection can't migrate, and must still list usage.
	readOnly, err := NewSQLiteStore(Config{Enabled: true, Path: path, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := readOnly.ListModelUsage(ctx, "chat")
	if err != nil || len(rows) != 1 || rows[0].CacheWriteTokens != 40 || rows[0].CacheWrite1hTokens != 0 {
		t.Fatalf("read-only v82 usage=%+v err=%v", rows, err)
	}
	if PromptCache(readOnly) != nil {
		t.Fatal("read-only store offered settings")
	}
	_ = readOnly.Close()

	// A failed migration leaves v82 intact, then the retry completes.
	if _, err := store.db.Exec(`CREATE VIEW session_prompt_cache AS SELECT 1; ALTER TABLE session_model_usage RENAME TO parked`); err != nil {
		t.Fatal(err)
	}
	if err := initSchema(store.db); err == nil {
		t.Fatal("migration ignored a missing usage table")
	}
	var version int
	if err := store.db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != 82 {
		t.Fatalf("version after failure = %d %v", version, err)
	}
	if _, err := store.db.Exec(`DROP VIEW session_prompt_cache; ALTER TABLE parked RENAME TO session_model_usage`); err != nil {
		t.Fatal(err)
	}
	if err := initSchema(store.db); err != nil {
		t.Fatal(err)
	}
	upgraded, err := sqliteutil.SchemaSignature(ctx, store.db)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fresh, upgraded) {
		t.Fatalf("upgraded schema differs:\n%v\n%v", fresh, upgraded)
	}

	usage.CacheWrite1hTokens = 30
	if err := store.RecordModelUsage(ctx, "chat", usage); err != nil {
		t.Fatal(err)
	}
	rows, err = store.ListModelUsage(ctx, "chat")
	if err != nil || len(rows) != 1 || rows[0].CacheWriteTokens != 80 || rows[0].CacheWrite1hTokens != 30 {
		t.Fatalf("usage=%+v err=%v", rows, err)
	}
}
