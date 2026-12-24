// Package modelusagedb owns the per-model session usage table and its SQL.
package modelusagedb

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/sqliteutil"
)

// SchemaV58 is applied as the v58 migration, as part of the canonical
// schema for fresh databases, and again by the v59 migration for databases that
// reached 58 without it. It carries the v59 timing columns too, so the v59
// migration only has to ALTER a table that predates them.
const SchemaV58 = `
CREATE TABLE IF NOT EXISTS session_model_usage (
 session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 model TEXT NOT NULL,
 kind TEXT NOT NULL,
 input_tokens INTEGER NOT NULL DEFAULT 0,
 output_tokens INTEGER NOT NULL DEFAULT 0,
 cached_input_tokens INTEGER NOT NULL DEFAULT 0,
 cache_write_tokens INTEGER NOT NULL DEFAULT 0,
 llm_turns INTEGER NOT NULL DEFAULT 0,
 tool_calls INTEGER NOT NULL DEFAULT 0,
 llm_ms INTEGER NOT NULL DEFAULT 0,
 tool_ms INTEGER NOT NULL DEFAULT 0,
 updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
 PRIMARY KEY(session_id, model, kind)
);
`

// oneHourColumn counts the part of cache_write_tokens written to a one-hour
// cache. Rows from before v83 only had five-minute writes.
const oneHourColumn = "cache_write_1h_tokens"

// AddOneHourColumnV83 follows SchemaV58, whose released text is frozen.
const AddOneHourColumnV83 = `
ALTER TABLE session_model_usage ADD COLUMN ` + oneHourColumn + ` INTEGER NOT NULL DEFAULT 0;`

// webSearchColumn counts provider-run searches, which are billed per search.
const webSearchColumn = "web_search_requests"

// AddWebSearchColumnV84 follows AddOneHourColumnV83 in a new database.
const AddWebSearchColumnV84 = `
ALTER TABLE session_model_usage ADD COLUMN ` + webSearchColumn + ` INTEGER NOT NULL DEFAULT 0;`

// MigrateV83 adds the one-hour cache write counter without a backfill.
func MigrateV83(db sqliteutil.Executor) error {
	return addColumn(db, oneHourColumn, AddOneHourColumnV83)
}

// MigrateV84 adds the web search counter. Searches made before it weren't
// recorded, so there is nothing to backfill.
func MigrateV84(db sqliteutil.Executor) error {
	return addColumn(db, webSearchColumn, AddWebSearchColumnV84)
}

func addColumn(db sqliteutil.Executor, column, ddl string) error {
	exists, err := sqliteutil.ColumnExists(db, "session_model_usage", column)
	if err != nil {
		return fmt.Errorf("inspect session_model_usage.%s: %w", column, err)
	}
	if exists {
		return nil
	}
	if _, err := db.Exec(ddl); err != nil {
		return fmt.Errorf("add session_model_usage.%s: %w", column, err)
	}
	return nil
}

// RecordSQL adds one share of usage to a session, model, kind and biller.
const RecordSQL = `
INSERT INTO session_model_usage (
       session_id, model, kind, provider, price_model, billing, reported_cost_usd,
       input_tokens, output_tokens, cached_input_tokens, cache_write_tokens, cache_write_1h_tokens, web_search_requests,
       llm_turns, tool_calls, llm_ms, tool_ms, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(session_id, model, kind, provider, price_model, billing) DO UPDATE SET
       reported_cost_usd = reported_cost_usd + excluded.reported_cost_usd,
       input_tokens = input_tokens + excluded.input_tokens,
       output_tokens = output_tokens + excluded.output_tokens,
       cached_input_tokens = cached_input_tokens + excluded.cached_input_tokens,
       cache_write_tokens = cache_write_tokens + excluded.cache_write_tokens,
       cache_write_1h_tokens = cache_write_1h_tokens + excluded.cache_write_1h_tokens,
       web_search_requests = web_search_requests + excluded.web_search_requests,
       llm_turns = llm_turns + excluded.llm_turns,
       tool_calls = tool_calls + excluded.tool_calls,
       llm_ms = llm_ms + excluded.llm_ms,
       tool_ms = tool_ms + excluded.tool_ms,
       updated_at = excluded.updated_at`

// usageColumns are the columns scanTargets reads, with the value for a session
// that has no rows or a schema that predates the column.
var usageColumns = []struct{ name, missing string }{
	{"model", "''"}, {"kind", "''"}, {"provider", "''"}, {"price_model", "''"}, {"billing", "''"}, {"reported_cost_usd", "0.0"},
	{"input_tokens", "0"}, {"output_tokens", "0"}, {"cached_input_tokens", "0"}, {"cache_write_tokens", "0"},
	{oneHourColumn, "0"}, {webSearchColumn, "0"},
	{"llm_turns", "0"}, {"tool_calls", "0"}, {"llm_ms", "0"}, {"tool_ms", "0"},
}

// selectColumns selects usageColumns from alias u. Only a read-only connection
// can be open on an older schema.
func selectColumns(db sqliteutil.Executor, readOnly bool) string {
	var columns []string
	if readOnly {
		// One schema probe for all optional columns, even on pre-v86 stores.
		if rows, err := db.Query(`SELECT * FROM session_model_usage LIMIT 0`); err == nil {
			columns, _ = rows.Columns()
			rows.Close()
		}
	}
	var out []string
	for _, column := range usageColumns {
		if columns != nil && !slices.Contains(columns, column.name) {
			out = append(out, column.missing)
			continue
		}
		out = append(out, "COALESCE(u."+column.name+", "+column.missing+")")
	}
	return strings.Join(out, ", ")
}

func (u *Usage) scanTargets() []any {
	return []any{
		&u.Model, &u.Kind, &u.Billing.Provider, &u.Billing.PriceModel, &u.Billing.Mode, &u.Billing.ReportedCostUSD,
		&u.InputTokens, &u.OutputTokens, &u.CachedInputTokens, &u.CacheWriteTokens, &u.CacheWrite1hTokens, &u.WebSearchRequests,
		&u.LLMTurns, &u.ToolCalls, &u.LLMMS, &u.ToolMS,
	}
}

// List returns a session's rows, largest first.
func List(ctx context.Context, db *sql.DB, readOnly bool, sessionID string) ([]Usage, error) {
	// The primary key's leading column serves the session lookup, so no extra
	// index is carried for it.
	rows, err := db.QueryContext(ctx, `
SELECT `+selectColumns(db, readOnly)+`
FROM session_model_usage u
WHERE u.session_id = ?
ORDER BY (u.input_tokens + u.output_tokens + u.cached_input_tokens + u.cache_write_tokens) DESC,
         u.model ASC, u.kind ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list model usage: %w", err)
	}
	defer rows.Close()
	var out []Usage
	for rows.Next() {
		var entry Usage
		if err := rows.Scan(entry.scanTargets()...); err != nil {
			return nil, fmt.Errorf("scan model usage: %w", err)
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read model usage: %w", err)
	}
	return out, nil
}

// ChildWebSearches sums the recorded searches of each child of parentID,
// leaving out children that made none.
func ChildWebSearches(ctx context.Context, db *sql.DB, parentID string) (map[string]int, error) {
	rows, err := db.QueryContext(ctx, `
SELECT u.session_id, SUM(u.web_search_requests)
FROM session_model_usage u JOIN sessions s ON s.id = u.session_id
WHERE s.parent_id = ? AND u.web_search_requests > 0
GROUP BY u.session_id`, parentID)
	if err != nil {
		return nil, fmt.Errorf("list child web searches: %w", err)
	}
	defer rows.Close()
	searches := map[string]int{}
	for rows.Next() {
		var id string
		var count int
		if err := rows.Scan(&id, &count); err != nil {
			return nil, fmt.Errorf("scan child web searches: %w", err)
		}
		searches[id] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read child web searches: %w", err)
	}
	return searches, nil
}
