package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestSteeringMigrationPreservesLegacyPayloadOrderAndCascade(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	must.NoErr(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	must.NoErr(t, must.ErrOf(db.Exec("PRAGMA foreign_keys=ON;"+schema+projectsSchemaV47+changeLogSchemaV52+attentionSchemaV54)))
	must.NoErr(t, must.ErrOf(db.Exec(`DROP TABLE session_pending_steering; DROP TABLE session_steering_sequence;
 CREATE TABLE schema_version(id INTEGER PRIMARY KEY CHECK(id=1),version INTEGER NOT NULL);
 INSERT INTO schema_version VALUES(1,55);
 INSERT INTO sessions(id,provider,model) VALUES('legacy','test','model');`)))
	for _, migration := range migrations {
		if migration.version == 50 {
			must.NoErr(t, migration.up(db))
		}
	}
	message := core.UserText("keep full context")
	message.Parts = append(message.Parts, core.Part{Type: core.PartImage, ImageData: &core.ToolImageData{MediaType: "image/png", Base64: "original-bytes"}})
	payload, err := json.Marshal(message)
	must.NoErr(t, err)
	for _, id := range []string{"b", "a"} {
		must.NoErr(t, must.ErrOf(db.Exec(`INSERT INTO session_pending_interjections(session_id,id,message,display_text,attachment_summary,created_at) VALUES('legacy',?,?,?,'image','2026-01-01 00:00:00')`, id, string(payload), "visible guidance")))
	}
	must.NoErr(t, initSchema(db))
	store := &SQLiteStore{db: db}
	pending, err := store.ListPendingSteering(context.Background(), "legacy")
	must.NoErr(t, err)
	if len(pending) != 2 || pending[0].ID != "a" || pending[1].ID != "b" || pending[0].AcceptanceSequence != 1 || pending[1].AcceptanceSequence != 2 {
		t.Fatalf("historical order: %+v", pending)
	}
	for _, entry := range pending {
		encoded, _ := json.Marshal(entry.Message)
		if string(encoded) != string(payload) || entry.Origin != engine.SteeringOriginLegacy || entry.DisplayText != "visible guidance" {
			t.Fatalf("payload changed: %+v", entry)
		}
	}
	must.NoErr(t, must.ErrOf(db.Exec(`DELETE FROM sessions WHERE id='legacy'`)))
	var count int
	if err = db.QueryRow(`SELECT count(*) FROM session_pending_steering`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("cascade count=%d err=%v", count, err)
	}
}
