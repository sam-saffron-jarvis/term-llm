package session

import (
	"fmt"

	"github.com/term-llm/term-llm/internal/session/activetimedb"
	"github.com/term-llm/term-llm/internal/session/cacherouting"
	"github.com/term-llm/term-llm/internal/session/codecelldb"
	"github.com/term-llm/term-llm/internal/session/modelevidence"
	"github.com/term-llm/term-llm/internal/session/modelusagedb"
	"github.com/term-llm/term-llm/internal/session/promptcachedb"
	"github.com/term-llm/term-llm/internal/session/promptwindowdb"
	"github.com/term-llm/term-llm/internal/session/spilldb"
	"github.com/term-llm/term-llm/internal/sqliteutil"
)

// schemaVersion is the current schema version.
// - Fresh databases get the full schema from `schema` const and start at this version
// - Existing databases run migrations to reach this version
// Increment when adding new migrations.
const (
	projectSchemaVersion = 47
	schemaVersion        = 87
	recentFreshSchema    = codecelldb.SchemaV82 + promptcachedb.FreshV83 + modelusagedb.AddWebSearchColumnV84 + promptwindowdb.SchemaV85 + modelusagedb.FreshV86 + spilldb.SchemaV87
)

var recentSessionMigrations = []migration{
	{version: 74, description: "persist the cache routing ID that forks inherit", up: cacherouting.MigrateV74},
	{version: 75, description: "rename pre-release sessions.prompt_cache_key to cache_routing_id", up: cacherouting.MigrateV75},
	{version: 76, description: "persist response and session active time", up: activetimedb.MigrateV76},
	{version: 77, description: "repair missing active turn fence on pre-release databases", up: activetimedb.MigrateV77},
	{version: 78, description: "persist last resolved main model selection", up: modelevidence.MigrateV78},
	{version: 79, description: "persist delegated agent presentation label", up: MigrateAgentRunLabelV79},
	{version: 80, description: "persist durable agent watches", up: MigrateAgentWatchesV80},
	{version: 81, description: "reserve compact per-parent agent handles", up: MigrateAgentHandlesV81},
	{version: 82, description: "reserve compact per-session script cell IDs", up: codecelldb.MigrateV82},
	{version: 83, description: "persist prompt cache lifetime settings and one-hour cache writes", up: promptcachedb.MigrateV83},
	{version: 84, description: "count provider-run web searches", up: modelusagedb.MigrateV84},
	{version: 85, description: "persist durable prompt window snapshots", up: promptwindowdb.MigrateV85},
	{version: 86, description: "record who billed usage and announce changes", up: modelusagedb.MigrateV86},
	{version: 87, description: "persist per-session automatic spill counters", up: spilldb.MigrateV87},
}

// migration represents a schema migration.
type migration struct {
	version     int
	description string
	up          func(db schemaExecutor) error
}

type schemaExecutor = sqliteutil.Executor

func migratePushClientKindV67(db schemaExecutor) error {
	exists, err := sqliteutil.ColumnExists(db, "push_subscriptions", "client_kind")
	if err != nil {
		return fmt.Errorf("inspect push_subscriptions.client_kind: %w", err)
	}
	if !exists {
		if _, err := db.Exec(`ALTER TABLE push_subscriptions ADD COLUMN client_kind TEXT NOT NULL DEFAULT 'browser' CHECK (client_kind IN ('browser', 'app'))`); err != nil {
			return fmt.Errorf("add push_subscriptions.client_kind: %w", err)
		}
	}
	return nil
}
