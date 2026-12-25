package proxy

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/sqliteutil"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestAccountSchema2MigrationPreservesGrantsAndHistoryRollback(t *testing.T) {
	must.NoErr(t, sqliteutil.ValidateMigrations(migrations, 2, schemaVersion, true))
	s := testService(t)
	r := Route{Name: "legacy", LocalPrefix: "/legacy/", Upstream: "https://api.example.test/base/", Enabled: true}
	configure(t, s, Config{Routes: []Route{r}}, nil)
	token := caller(t, s, r.Name)
	rec := Record{ID: "legacy-row", CallerID: "legacy-caller", Route: r.Name, Path: "/old", Method: "POST", Started: 1, Outcome: "unknown"}
	must.NoErr(t, s.store.start(context.Background(), &rec))
	var before string
	must.NoErr(t, s.store.db.QueryRow("SELECT data FROM requests WHERE id=?", rec.ID).Scan(&before))
	// Faithful schema2 shape: all pre-account tables/indexes are unchanged.
	must.NoErr(t, must.ErrOf(s.store.db.Exec(removeProxyV14+removeProxyV13+removeProxyV12+removeProxyV10+removeProxyV7+removeProxyV6+"DROP TABLE accounts; DROP TABLE money_history; DROP TABLE money_settings; PRAGMA user_version=2;")))
	failure := errors.New("synthetic failure after schema and marker writes")
	err := sqliteutil.WithImmediateMigrationTx(context.Background(), s.store.db, func(tx sqliteutil.Executor) error {
		if e := migrations[1].Up(tx); e != nil {
			return e
		}
		if _, e := tx.Exec("PRAGMA user_version=3"); e != nil {
			return e
		}
		return failure
	})
	if !errors.Is(err, failure) {
		t.Fatal(err)
	}
	var marker, tables int
	s.store.db.QueryRow("PRAGMA user_version").Scan(&marker)
	s.store.db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name='accounts'").Scan(&tables)
	if marker != 2 || tables != 0 {
		t.Fatal("account migration did not roll back", marker, tables)
	}
	must.NoErr(t, s.store.initialize())
	must.NoErr(t, must.ErrOf(s.store.authorize(token, s.snap.routes[0])), "schema2 exact grant invalidated")
	var after string
	s.store.db.QueryRow("SELECT data FROM requests WHERE id=?", rec.ID).Scan(&after)
	if before != after {
		t.Fatal("history JSON changed on migration")
	}
	fresh, err := sql.Open("sqlite", ":memory:")
	must.NoErr(t, err)
	defer fresh.Close()
	must.NoErr(t, must.ErrOf(fresh.Exec(schema)))
	got, err := sqliteutil.SchemaSignature(context.Background(), s.store.db)
	must.NoErr(t, err)
	want, err := sqliteutil.SchemaSignature(context.Background(), fresh)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal("fresh/migrated schema mismatch", err)
	}
	opts := s.opts
	s.Close()
	restarted, err := Open(opts)
	must.NoErr(t, err)
	defer restarted.Close()
	must.NoErr(t, must.ErrOf(restarted.store.authorize(token, restarted.snap.routes[0])), "migrated grant lost on restart")
}

func TestAccountFULLCustodyWritesAndRollback(t *testing.T) {
	s := testService(t)
	err := s.store.accountWrite(context.Background(), func(tx *sql.Tx) error {
		var value int
		if e := tx.QueryRow("PRAGMA synchronous").Scan(&value); e != nil {
			return e
		}
		if value != 2 {
			t.Fatalf("custody transaction is not synchronous FULL: %d", value)
		}
		_, e := tx.Exec("INSERT INTO accounts VALUES('rolled-back','copilot','ready',1,0,0,'{}')")
		if e != nil {
			return e
		}
		return errors.New("synthetic rollback")
	})
	if err == nil {
		t.Fatal("failed custody commit reported success")
	}
	var count, value int
	s.store.db.QueryRow("SELECT count(*) FROM accounts").Scan(&count)
	s.store.db.QueryRow("PRAGMA synchronous").Scan(&value)
	if count != 0 || value != 1 {
		t.Fatal("custody rollback/durability isolation", count, value)
	}
}

func TestAccountOperatorBootstrapOnceAndCrashFenceRestart(t *testing.T) {
	var issuer atomic.Int32
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issuer.Add(1)
		io.WriteString(w, `{"access_token":"synthetic-rotated-access","refresh_token":"synthetic-rotated-refresh","expires_in":3600}`)
	}))
	defer up.Close()
	s := testService(t)
	opts := s.opts
	s.Close()
	dir := t.TempDir()
	private := filepath.Join(dir, "account.json")
	operator := filepath.Join(dir, "operator.yaml")
	data, _ := json.Marshal(map[string]any{"access_token": "synthetic-imported-access", "refresh_token": "synthetic-imported-refresh", "account_id": "synthetic-identity", "expires_at": time.Now().Add(-time.Hour).Unix(), "issuer": up.URL + "/oauth/token", "origins": []string{up.URL}})
	must.NoErr(t, os.WriteFile(private, data, 0600))
	must.NoErr(t, os.WriteFile(operator, []byte("routes: []\naccounts:\n  home:\n    kind: chatgpt\n    file: "+private+"\n"), 0600))
	opts.ConfigFile = operator
	first, err := Open(opts)
	must.NoErr(t, err)
	first.transport.TLSClientConfig = up.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	a, err := first.ensureAccount(context.Background(), "home", 0)
	if err != nil || a.Generation != 2 {
		t.Fatal("bootstrap refresh", err, a.Generation)
	}
	cookie, csrf := loginAdmin(t, first)
	rr := adminRequest(first, "GET", "export", nil, cookie, csrf)
	if strings.Contains(rr.Body.String(), private) || strings.Contains(rr.Body.String(), "accounts:") {
		t.Fatal("export leaked host-only bootstrap reference")
	}
	first.Close()
	next, err := Open(opts)
	must.NoErr(t, err)
	a, err = next.store.account("home")
	if err != nil || a.Generation != 2 || a.credentials.RefreshToken != "synthetic-rotated-refresh" {
		t.Fatal("restart reimported stale bootstrap", err, a.Generation)
	}
	// Model a crash after committing the attempt, before receiving/persisting a
	// result. The source file still contains the old token: it must not be reused.
	must.NoErr(t, next.store.fenceAccount(context.Background(), "home", 2))
	next.Close()
	recovered, err := Open(opts)
	must.NoErr(t, err)
	defer recovered.Close()
	a, err = recovered.store.account("home")
	if err != nil || a.State != "needs_login" {
		t.Fatal("fence recovery", a.State, err)
	}
	if _, err = recovered.ensureAccount(context.Background(), "home", 0); err == nil || issuer.Load() != 1 {
		t.Fatal("uncertain refresh automatically reused", err, issuer.Load())
	}
}

func TestAccountBootstrapPermissionsAndUIImport(t *testing.T) {
	s := testService(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "public.json")
	data := `{"github_token":"synthetic-github-token"}`
	must.NoErr(t, os.WriteFile(path, []byte(data), 0644))
	// Set the public bits explicitly; a restrictive runner umask may mask WriteFile's mode.
	must.NoErr(t, os.Chmod(path, 0644))
	s.opts.ConfigFile = "operator.yaml"
	c := Config{Accounts: map[string]AccountRef{"home": {Kind: "copilot", File: path}}}
	if err := s.bootstrapAccounts(context.Background(), c); err == nil {
		t.Fatal("public account bootstrap accepted")
	}
	must.NoErr(t, os.Chmod(path, 0600))
	s.opts.ConfigFile = ""
	if err := s.bootstrapAccounts(context.Background(), c); err == nil {
		t.Fatal("UI mode imported private operator file")
	}
	cookie, csrf := loginAdmin(t, s)
	rr := adminRequest(s, "POST", "import", map[string]any{"revision": s.snap.revision, "yaml": "routes: []\naccounts:\n  home:\n    kind: copilot\n    file: " + path}, cookie, csrf)
	webtest.Status(t, rr, 400, "admin import accepted bootstrap reference")
	infos, err := s.store.accountInfos()
	if err != nil || len(infos) != 0 {
		t.Fatal("rejected bootstrap persisted account", err, len(infos))
	}
}
