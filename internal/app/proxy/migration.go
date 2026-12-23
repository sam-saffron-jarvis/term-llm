package proxy

import (
	"context"
	"fmt"
	"log"

	"github.com/term-llm/term-llm/internal/app/proxy/legacyconfig"
	"github.com/term-llm/term-llm/internal/app/proxy/mcpbridge"
	"github.com/term-llm/term-llm/internal/app/proxy/moneytimeline"
	"github.com/term-llm/term-llm/internal/app/proxy/secretbox"
	"github.com/term-llm/term-llm/internal/sqliteutil"
)

const schemaVersion = 17

// Preserve spend across provider renames without rewriting frozen history.
const spendSchemaV16 = `
CREATE TABLE spend_renames (
 previous TEXT NOT NULL, through_revision INTEGER NOT NULL, provider TEXT NOT NULL,
 PRIMARY KEY(previous, through_revision)
);`

// SQLite secondary indexes already carry the rowid (seq) as a tie-breaker.
const requestFilterIndexesV10 = `
CREATE INDEX requests_method ON requests(method);
CREATE INDEX requests_outcome ON requests(outcome);
CREATE INDEX requests_paths ON requests(
 (CASE WHEN substr(path,1,1)='/' THEN path ELSE '/'||path END),
 (COALESCE(CASE WHEN json_valid(data) THEN json_extract(data,'$.local_prefix') END,'')||ltrim(path,'/'))
);
`

const emptyProviderConfig = legacyconfig.EmptyProviderConfig

const adminKeySchemaV6 = `
CREATE UNIQUE INDEX callers_external_id ON callers(external_id) WHERE external_id != '' AND revoked = 0;
CREATE TABLE admin_keys (
 id TEXT PRIMARY KEY, name TEXT NOT NULL, hash TEXT UNIQUE NOT NULL,
 created INTEGER NOT NULL, last_used INTEGER NOT NULL DEFAULT 0
);`

// This frozen schema is retained only for the version-4 migration. Native
// login replaced browser pairing in version 5, which drops these tables.
const legacyConnectSchemaV4 = `
CREATE TABLE connect_requests (
 id TEXT PRIMARY KEY, secret_hash TEXT NOT NULL, peer TEXT NOT NULL,
 status TEXT NOT NULL, expires INTEGER NOT NULL, retained_until INTEGER NOT NULL,
 result_expires INTEGER NOT NULL DEFAULT 0, data TEXT NOT NULL
);
CREATE INDEX connect_requests_peer ON connect_requests(peer,status,expires);
CREATE TABLE connect_managed (
 account TEXT PRIMARY KEY, route TEXT UNIQUE NOT NULL, prefix TEXT UNIQUE NOT NULL,
 authority TEXT NOT NULL, spec TEXT NOT NULL, request_id TEXT NOT NULL
);`

// Version 1 was the initial acceptance build, not a released schema. Its grants
// knew only an origin, so their original delegated base/key scope cannot be
// reconstructed safely. Keep callers/tokens/history, but require explicit regrant.
var migrations = []sqliteutil.Migration{{
	Version: 2, Description: "bind caller grants to exact route authority",
	Up: func(tx sqliteutil.Executor) error {
		if _, err := tx.Exec("ALTER TABLE grants RENAME COLUMN origin TO authority"); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM grants")
		return err
	},
}, {Version: 3, Description: "durable renewable account custody", Up: func(tx sqliteutil.Executor) error {
	if _, err := tx.Exec(accountSchema); err != nil {
		return err
	}
	return initializeMoneySchema(tx)
}}, {Version: 4, Description: "bounded fresh-approved Claude connect receipts", Up: func(tx sqliteutil.Executor) error { _, err := tx.Exec(legacyConnectSchemaV4); return err }}, {Version: 5, Description: "native Claude token vault replaces browser pairing", Up: func(tx sqliteutil.Executor) error {
	if _, err := tx.Exec("DROP TABLE connect_requests; DROP TABLE connect_managed;"); err != nil {
		return err
	}
	_, err := tx.Exec(claudeVaultSchema)
	return err
}}, {Version: 6, Description: "admin API keys and caller provisioning metadata", Up: migrateAdminKeys}, {Version: 7, Description: "shared Claude login enrollment", Up: func(tx sqliteutil.Executor) error {
	_, err := tx.Exec(claudeSharedSchema)
	return err
}}, {Version: 8, Description: "account-owned native subscription credentials", Up: migrateSharedNativeAccounts},
	{Version: 9, Description: "stored provider families and unbound secrets", Up: func(tx sqliteutil.Executor) error {
		return legacyconfig.MigrateProviderFamilies(tx, nil, validateConfigStructure)
	}},
	{Version: 10, Description: "index request method, outcome and path filters", Up: func(tx sqliteutil.Executor) error {
		_, err := tx.Exec(requestFilterIndexesV10)
		return err
	}},
	{Version: 11, Description: "shorten built-in provider display labels", Up: legacyconfig.MigrateProviderLabelsV11},
	{Version: 12, Description: "index timeline evidence in dirty UTC slots", Up: migrateMoneyRollupV12},
	{Version: 13, Description: "store relay header values with their grants", Up: migrateRelayValuesV13},
	{Version: 14, Description: "encrypted custody table for structured signing secrets", Up: migrateStructuredSecretsV14},
	{Version: 15, Description: "isolated remote MCP registrations and approvals", Up: func(tx sqliteutil.Executor) error { _, err := tx.Exec(mcpbridge.SchemaV15); return err }},
	{Version: 16, Description: "carry current spending across provider renames", Up: func(tx sqliteutil.Executor) error { _, err := tx.Exec(spendSchemaV16); return err }},
	{Version: 17, Description: "summarize spending in timeline slots", Up: func(tx sqliteutil.Executor) error {
		_, err := tx.Exec(moneytimeline.SpendSchemaV17 + moneytimeline.SeedSpendV17)
		return err
	}},
}

func migrateAdminKeys(tx sqliteutil.Executor) error {
	for _, column := range []struct{ name, alter string }{
		{"created_by", "ALTER TABLE callers ADD COLUMN created_by TEXT NOT NULL DEFAULT ''"},
		{"external_id", "ALTER TABLE callers ADD COLUMN external_id TEXT NOT NULL DEFAULT ''"},
	} {
		present, err := sqliteutil.ColumnExists(tx, "callers", column.name)
		if err != nil {
			return err
		}
		if !present {
			if _, err := tx.Exec(column.alter); err != nil {
				return err
			}
		}
	}
	_, err := tx.Exec(adminKeySchemaV6)
	return err
}

func (s *store) initialize(fileConfig ...*Config) error {
	var file *Config
	if len(fileConfig) > 0 {
		file = fileConfig[0]
	}
	var invalidated int
	err := sqliteutil.WithImmediateMigrationTx(context.Background(), s.db, func(tx sqliteutil.Executor) error {
		var v int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
			return err
		}
		if v == schemaVersion {
			return nil
		}
		if v < 0 || v > schemaVersion {
			return fmt.Errorf("proxy schema version %d is not supported (maximum %d)", v, schemaVersion)
		}
		if v == 0 {
			return createSchema(tx)
		}
		if v < 2 {
			if err := tx.QueryRow("SELECT count(*) FROM grants").Scan(&invalidated); err != nil {
				return err
			}
		}
		for _, migration := range migrations {
			if migration.Version <= v {
				continue
			}
			up := migration.Up
			if file != nil && migration.Version == 9 {
				up = func(tx sqliteutil.Executor) error {
					return legacyconfig.MigrateProviderFamilies(tx, file, validateConfigStructure)
				}
			}
			if err := up(tx); err != nil {
				return fmt.Errorf("proxy migration %d (%s): %w", migration.Version, migration.Description, err)
			}
			if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", migration.Version)); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && invalidated > 0 {
		log.Printf("proxy: schema upgrade removed %d origin-only grants; client tokens remain valid after explicit regrant in Clients", invalidated)
	}
	return err
}
func createSchema(tx sqliteutil.Executor) error {
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'").Scan(&n); err != nil {
		return err
	}
	if n != 0 {
		return fmt.Errorf("unknown unversioned proxy schema")
	}
	if _, err := tx.Exec(schema); err != nil {
		return err
	}
	return nil
}

// Never promote one client's credentials into a login for other clients.
// Keep every route and grant; an operator must reconnect each converted slot.
func migrateSharedNativeAccounts(tx sqliteutil.Executor) error {
	if _, err := tx.Exec(`UPDATE accounts SET state='needs_login', generation=generation+1, expires=0,
		data=json_set(json_remove(data,'$.claude_shared_cipher','$.refresh'),
			'$.credentials',json_object('mode','shared_vault'), '$.claude_shared_id','ns_'||lower(hex(randomblob(32))),
			'$.identity_version',coalesce(json_extract(data,'$.identity_version'),0)+1)
		WHERE kind IN ('claude-code','agy-bin') AND
			(coalesce(json_extract(data,'$.credentials.mode'),'')!='shared_vault' OR coalesce(json_extract(data,'$.claude_shared_id'),'')='')`); err != nil {
		return err
	}
	_, err := tx.Exec("DROP TABLE claude_vault")
	return err
}

// decodeCurrentConfig rejects legacy YAML before the strict decoder reports
// unknown fields. The size bound also applies to the lenient pre-parse.
func decodeCurrentConfig(data []byte, fragment bool) (Config, error) {
	if len(data) <= maxConfig {
		check := legacyconfig.CheckLegacyFile
		if fragment {
			check = legacyconfig.CheckLegacyFragment
		}
		if err := check(data); err != nil {
			return Config{}, err
		}
	}
	return decodeConfig(data)
}

func migrateMoneyRollupV12(tx sqliteutil.Executor) error {
	if _, err := tx.Exec(moneytimeline.RollupSchemaV12); err != nil {
		return fmt.Errorf("create rollup: %w", err)
	}
	if _, err := tx.Exec(moneytimeline.SeedRollupV12); err != nil {
		return fmt.Errorf("seed dirty slots: %w", err)
	}
	return nil
}

func migrateRelayValuesV13(tx sqliteutil.Executor) error {
	present, err := sqliteutil.ColumnExists(tx, "grants", "client_values")
	if err != nil || present {
		return err
	}
	_, err = tx.Exec("ALTER TABLE grants ADD COLUMN client_values TEXT NOT NULL DEFAULT '{}'")
	return err
}

func migrateStructuredSecretsV14(tx sqliteutil.Executor) error {
	_, err := tx.Exec(secretbox.SchemaV14)
	return err
}
