package session

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/modelpolicy"
	"github.com/term-llm/term-llm/internal/session/modelusagedb"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestSessionModelPolicyPersistsAndBranches(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	source := &Session{ID: NewID(), Provider: "debug", Model: "allowed", ModelPolicy: modelpolicy.Policy{}.With("boss", []string{"debug:allowed"})}
	must.NoErr(t, store.Create(ctx, source))
	got, err := store.Get(ctx, source.ID)
	if err != nil || !got.ModelPolicy.Restricted() {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	anchor := addBranchTestMessage(t, store, source.ID, core.UserText("branch me"))
	branch, branchErr := store.CreateBranch(ctx, source.ID, CreateBranchOptions{AnchorMessageID: anchor.ID})
	must.NoErr(t, branchErr)
	if branch.Session == nil || len(branch.Session.ModelPolicy.Rules) != 1 {
		t.Fatalf("branch policy = %+v", branch.Session)
	}
	got.ModelPolicy = got.ModelPolicy.With("supervisor", []string{"debug:*"})
	must.NoErr(t, store.Update(ctx, got))
	got, err = store.Get(ctx, source.ID)
	if err != nil || len(got.ModelPolicy.Rules) != 2 {
		t.Fatalf("Update/Get = %+v, %v", got, err)
	}
	must.NoErr(t, must.ErrOf(store.db.Exec(`UPDATE sessions SET model_policy = NULL WHERE id = ?`, source.ID)))
	got, err = store.Get(ctx, source.ID)
	if err != nil || got.ModelPolicy.Restricted() {
		t.Fatalf("legacy unrestricted = %+v, %v", got, err)
	}
}

func TestSessionModelPolicyMigrationV64(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	must.NoErr(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	legacy := schema + projectsSchemaV47 + changeLogSchemaV52 + attentionSchemaV54 + rushSchemaV57 + modelusagedb.SchemaV58 + agentRunSchemaV63
	// Synthetic v63 schema fixture: omit the newly introduced column.
	legacy = strings.Replace(legacy, "	model_policy TEXT,\n", "", 1)
	must.NoErr(t, must.ErrOf(db.Exec(legacy)))
	must.NoErr(t, must.ErrOf(db.Exec(`CREATE TABLE schema_version (id INTEGER PRIMARY KEY CHECK (id=1),version INTEGER NOT NULL); INSERT INTO schema_version(id,version) VALUES(1,63); INSERT INTO sessions(id,provider,model) VALUES('old','debug','allowed')`)))
	must.NoErr(t, initSchema(db))
	var version int
	var stored sql.NullString
	must.NoErr(t, db.QueryRow(`SELECT version FROM schema_version`).Scan(&version))
	if err := db.QueryRow(`SELECT model_policy FROM sessions WHERE id='old'`).Scan(&stored); err != nil || stored.Valid || version != schemaVersion {
		t.Fatalf("version=%d stored=%v err=%v", version, stored, err)
	}
}

// A failed policy copy must roll back the INSERT, not leave an unrestricted child.
func TestBranchModelPolicyCopyFailureRollsBackChild(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	source := &Session{ID: NewID(), Provider: "debug", Model: "main", ModelPolicy: modelpolicy.Policy{}.With("boss", []string{"debug:main"})}
	must.NoErr(t, store.Create(ctx, source))
	anchor := addBranchTestMessage(t, store, source.ID, core.UserText("anchor"))
	must.NoErr(t, must.ErrOf(store.db.Exec(`CREATE TRIGGER reject_branch_policy BEFORE UPDATE OF model_policy ON sessions
 WHEN NEW.id <> '`+source.ID+`' BEGIN SELECT RAISE(ABORT, 'policy copy failed'); END`)))
	if _, err := store.CreateBranch(ctx, source.ID, CreateBranchOptions{AnchorMessageID: anchor.ID}); err == nil {
		t.Fatal("branch succeeded without copying policy")
	}
	var children int
	must.NoErr(t, store.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id <> ?`, source.ID).Scan(&children))
	if children != 0 {
		t.Fatalf("failed policy copy left %d unrestricted branches", children)
	}
}
