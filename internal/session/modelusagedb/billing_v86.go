package modelusagedb

import (
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/sqliteutil"
)

// ChangeKind is the session change log entry written when usage is recorded.
const ChangeKind = "session.usage_changed"

const tableV86 = `
CREATE TABLE session_model_usage (
 session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 model TEXT NOT NULL,
 kind TEXT NOT NULL,
 provider TEXT NOT NULL DEFAULT '',
 price_model TEXT NOT NULL DEFAULT '',
 billing TEXT NOT NULL DEFAULT '',
 reported_cost_usd REAL NOT NULL DEFAULT 0,
 input_tokens INTEGER NOT NULL DEFAULT 0,
 output_tokens INTEGER NOT NULL DEFAULT 0,
 cached_input_tokens INTEGER NOT NULL DEFAULT 0,
 cache_write_tokens INTEGER NOT NULL DEFAULT 0,
 cache_write_1h_tokens INTEGER NOT NULL DEFAULT 0,
 web_search_requests INTEGER NOT NULL DEFAULT 0,
 llm_turns INTEGER NOT NULL DEFAULT 0,
 tool_calls INTEGER NOT NULL DEFAULT 0,
 llm_ms INTEGER NOT NULL DEFAULT 0,
 tool_ms INTEGER NOT NULL DEFAULT 0,
 updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
 PRIMARY KEY(session_id, model, kind, provider, price_model, billing)
);`

// The triggers let the serve process announce usage recorded by any process.
// The index makes finding a session's children cheap at every tree level.
const triggersV86 = `
CREATE TRIGGER session_change_log_usage_insert AFTER INSERT ON session_model_usage BEGIN
    INSERT INTO session_change_log(kind, session_id) VALUES ('` + ChangeKind + `', NEW.session_id);
END;
CREATE TRIGGER session_change_log_usage_update AFTER UPDATE ON session_model_usage BEGIN
    INSERT INTO session_change_log(kind, session_id) VALUES ('` + ChangeKind + `', NEW.session_id);
END;
CREATE INDEX IF NOT EXISTS idx_sessions_parent ON sessions(parent_id) WHERE parent_id IS NOT NULL;`

// FreshV86 replaces the still empty table in a new database.
const FreshV86 = `
DROP TABLE session_model_usage;` + tableV86 + triggersV86

// MigrateV86 records who billed each share of usage. SQLite can't change a
// primary key in place, so the table is rebuilt; existing rows keep an unknown
// biller because nothing recorded it.
func MigrateV86(db sqliteutil.Executor) error {
	columns := []string{"session_id", "model", "kind", "input_tokens", "output_tokens", "cached_input_tokens",
		"cache_write_tokens", oneHourColumn, webSearchColumn, "llm_turns", "tool_calls", "llm_ms", "tool_ms", "updated_at"}
	for _, column := range []string{"provider", "price_model", "billing", "reported_cost_usd"} {
		exists, err := sqliteutil.ColumnExists(db, "session_model_usage", column)
		if err != nil {
			return fmt.Errorf("inspect session_model_usage.%s: %w", column, err)
		}
		if exists {
			columns = append(columns, column)
		}
	}
	list := strings.Join(columns, ", ")
	if _, err := db.Exec(`
CREATE TABLE session_model_usage_v85 AS SELECT ` + list + ` FROM session_model_usage;
DROP TABLE session_model_usage;` + tableV86 + `
INSERT INTO session_model_usage (` + list + `) SELECT ` + list + ` FROM session_model_usage_v85;
DROP TABLE session_model_usage_v85;` + triggersV86); err != nil {
		return fmt.Errorf("rebuild session_model_usage: %w", err)
	}
	return nil
}
