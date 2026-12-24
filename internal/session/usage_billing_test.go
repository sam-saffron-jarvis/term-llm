package session

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session/modelusagedb"
	"github.com/term-llm/term-llm/internal/sqliteutil"
)

func TestUsageBillingMigrationV86(t *testing.T) {
	store, path := newPromptCacheStore(t, "chat")
	ctx := t.Context()
	fresh, err := sqliteutil.SchemaSignature(ctx, store.db)
	if err != nil {
		t.Fatal(err)
	}
	// Rebuild the v85 table, whose key had no biller.
	if _, err := store.db.Exec(`DROP INDEX idx_sessions_parent;
CREATE TABLE old AS SELECT * FROM session_model_usage;
DROP TABLE session_model_usage;
CREATE TABLE session_model_usage (
 session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE, model TEXT NOT NULL, kind TEXT NOT NULL,
 input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0, cached_input_tokens INTEGER NOT NULL DEFAULT 0,
 cache_write_tokens INTEGER NOT NULL DEFAULT 0, llm_turns INTEGER NOT NULL DEFAULT 0, tool_calls INTEGER NOT NULL DEFAULT 0,
 updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP, llm_ms INTEGER NOT NULL DEFAULT 0, tool_ms INTEGER NOT NULL DEFAULT 0,
 cache_write_1h_tokens INTEGER NOT NULL DEFAULT 0, web_search_requests INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(session_id, model, kind));
DROP TABLE old;
INSERT INTO session_model_usage(session_id, model, kind, input_tokens, cache_write_tokens, cache_write_1h_tokens, web_search_requests, llm_turns, tool_ms)
VALUES('chat', 'm', 'main', 1, 40, 30, 2, 3, 4);
UPDATE schema_version SET version = 85`); err != nil {
		t.Fatal(err)
	}
	want := ModelUsage{Model: "m", Kind: ModelUsageMain, InputTokens: 1, CacheWriteTokens: 40, CacheWrite1hTokens: 30, WebSearchRequests: 2, LLMTurns: 3, ToolMS: 4}

	// A read-only connection can't migrate, and must still answer.
	readOnly, err := NewSQLiteStore(Config{Enabled: true, Path: path, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := readOnly.ListModelUsage(ctx, "chat")
	tree, ok, treeErr := UsageTree(ctx, readOnly, "chat", true)
	if err != nil || treeErr != nil || !ok || len(rows) != 1 || rows[0] != want || len(tree) != 1 || !slices.Equal(tree[0].Usage, rows) {
		t.Fatalf("read-only v85: rows %+v (%v), tree %+v (%v)", rows, err, tree, treeErr)
	}
	_ = readOnly.Close()

	original := migrations
	t.Cleanup(func() { migrations = original })
	migrations = slices.Clone(original)
	for i := range migrations {
		if migrations[i].version == 86 {
			migrations[i].up = func(db schemaExecutor) error {
				return errors.Join(modelusagedb.MigrateV86(db), errors.New("injected v86 failure after DDL"))
			}
		}
	}
	if err := initSchema(store.db); err == nil || !strings.Contains(err.Error(), "injected v86 failure") {
		t.Fatalf("injected failure: %v", err)
	}
	if rows, err := modelusagedb.List(ctx, store.db, true, "chat"); err != nil || len(rows) != 1 || rows[0] != want {
		t.Fatalf("after rollback: %+v, %v", rows, err)
	}
	migrations = original
	if err := initSchema(store.db); err != nil {
		t.Fatal(err)
	}
	if rows, err := store.ListModelUsage(ctx, "chat"); err != nil || len(rows) != 1 || rows[0] != want {
		t.Fatalf("after migration: %+v, %v", rows, err)
	}
	got, err := sqliteutil.SchemaSignature(ctx, store.db)
	if err != nil || !slices.Equal(got, fresh) {
		t.Fatalf("migrated schema differs from fresh (%v):\n got %v\nwant %v", err, got, fresh)
	}
}

func TestModelUsageKeepsBillersApart(t *testing.T) {
	store := newModelUsageStore(t)
	ctx := t.Context()
	createModelUsageSession(t, store, "chat")
	billing := []core.UsageBilling{
		{Provider: "work", Mode: core.BillingReported, ReportedCostUSD: 0.25},
		{Provider: "work", Mode: core.BillingMetered, PriceModel: "amazon-bedrock/m"},
		{Provider: "plan", Mode: core.BillingSubscription},
	}
	for range 2 {
		for i, b := range billing {
			if err := store.RecordModelUsage(ctx, "chat", NewModelUsage("m", ModelUsageMain, core.Usage{InputTokens: 10 - i, Billing: b}, 1, 0)); err != nil {
				t.Fatal(err)
			}
		}
	}
	billing[0].ReportedCostUSD = 0.5
	rows, err := store.ListModelUsage(ctx, "chat")
	if err != nil || len(rows) != 3 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	for i, row := range rows {
		if row.Billing != billing[i] || row.InputTokens != 2*(10-i) || row.Tokens().Billing != billing[i] {
			t.Errorf("row %d = %+v, want billing %+v", i, row, billing[i])
		}
	}
}

func TestUsageTreeFollowsDelegationOnly(t *testing.T) {
	store := newModelUsageStore(t)
	ctx := t.Context()
	for _, s := range []Session{
		{ID: "root", Name: "Root", Model: "m"}, {ID: "a", ParentID: "root", Agent: "developer"}, {ID: "b", ParentID: "root", Archived: true},
		{ID: "a1", ParentID: "a"}, {ID: "stranger"}, {ID: "stranger-child", ParentID: "stranger"},
	} {
		if err := store.Create(ctx, &s); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordModelUsage(ctx, s.ID, NewModelUsage("m", ModelUsageMain, core.Usage{InputTokens: 1}, 1, 0)); err != nil {
			t.Fatal(err)
		}
	}
	// A branch records its origin in session_branches, not as a parent.
	if _, err := store.db.Exec(`INSERT INTO sessions(id, provider, model, created_at, updated_at) VALUES('branch', 'p', 'm', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	ids := func(root string) string {
		tree, ok, err := UsageTree(ctx, store, root, true)
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		var out []string
		for _, node := range tree {
			out = append(out, fmt.Sprintf("%s<%s:%d", node.ID, node.ParentID, len(node.Usage)))
		}
		slices.Sort(out)
		return strings.Join(out, " ")
	}
	for root, want := range map[string]string{
		"root": "a1<a:1 a<root:1 b<root:1 root<:1", "a": "a1<a:1 a<root:1", "a1": "a1<a:1", "missing": "",
	} {
		if got := ids(root); got != want {
			t.Errorf("%s tree = %q, want %q", root, got, want)
		}
	}
	if got, err := DelegationAncestors(ctx, store, "a1"); err != nil || !slices.Equal(got, []string{"a", "root"}) {
		t.Errorf("ancestors = %v, %v", got, err)
	}
	if _, err := store.db.Exec(`UPDATE sessions SET parent_id = 'a1' WHERE id = 'root'`); err != nil {
		t.Fatal(err)
	}
	if got := ids("root"); got != "a1<a:1 a<root:1 b<root:1 root<a1:1" {
		t.Errorf("cyclic tree = %q", got)
	}
}

func TestUsageReadsDoNotWaitForWriter(t *testing.T) {
	store, _ := newPromptCacheStore(t, "root")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := store.RecordModelUsage(ctx, "root", NewModelUsage("m", ModelUsageMain, core.Usage{InputTokens: 2}, 1, 0)); err != nil {
		t.Fatal(err)
	}
	writer, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `UPDATE session_model_usage SET input_tokens = 9`); err != nil {
		t.Fatal(err)
	}
	if tree, ok, err := UsageTree(ctx, store, "root", false); err != nil || !ok || len(tree) != 1 || len(tree[0].Usage) != 1 || tree[0].Usage[0].InputTokens != 2 {
		t.Fatalf("tree: %+v, %v", tree, err)
	}
	if rows, err := store.ListModelUsage(ctx, "root"); err != nil || len(rows) != 1 || rows[0].InputTokens != 2 {
		t.Fatalf("usage: %+v, %v", rows, err)
	}
	if _, err := DelegationAncestors(ctx, store, "root"); err != nil {
		t.Fatal(err)
	}
	if _, err := ChildWebSearches(ctx, store, "root"); err != nil {
		t.Fatal(err)
	}
}
