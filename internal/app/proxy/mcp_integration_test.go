package proxy

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/secretbox"
	"github.com/term-llm/term-llm/internal/sqliteutil"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestMCPMigrationV15(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	must.NoErr(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	st := &store{db: db}
	execProxySQL(t, st, schema+removeProxyV15+`PRAGMA user_version=14;
 INSERT INTO callers(id,name,hash,created) VALUES('old','old','old',42);
 INSERT INTO grants(caller,route,authority) VALUES('old','legacy','old');
 CREATE TABLE mcp_approvals(placeholder TEXT);`)
	if err := st.initialize(); err == nil || proxyCount(t, st, "PRAGMA user_version") != 14 || proxyCount(t, st, `SELECT count(*) FROM sqlite_schema WHERE name='mcp_servers'`) != 0 {
		t.Fatal("failed migration leaked a table or moved marker")
	}
	execProxySQL(t, st, "DROP TABLE mcp_approvals")
	must.NoErr(t, st.initialize())
	got, err := sqliteutil.SchemaSignature(t.Context(), db)
	must.NoErr(t, err)
	want, err := sqliteutil.SchemaSignature(t.Context(), testService(t).store.db)
	if err != nil || !reflect.DeepEqual(got, want) || proxyCount(t, st, "SELECT count(*) FROM grants WHERE route='legacy'") != 1 {
		t.Fatal("v14 migration changed grants or differs from fresh database", err)
	}
}
func (d *demoBridge) request(method, path string, in any, want int) []byte {
	d.t.Helper()
	data, _ := json.Marshal(in)
	r, err := http.NewRequestWithContext(d.t.Context(), method, demoOrigin+"/_proxy/api/"+path, bytes.NewReader(data))
	must.NoErr(d.t, err)
	r.Header.Set("Origin", demoOrigin)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+d.admin)
	r.Header.Set("X-CSRF-Token", d.csrf)
	resp, err := d.browser.Do(r)
	must.NoErr(d.t, err, "admin request failed")
	defer resp.Body.Close()
	if resp.StatusCode != want {
		d.t.Fatalf("%s: got %d want %d", path, resp.StatusCode, want)
	}
	out, err := io.ReadAll(resp.Body)
	must.NoErr(d.t, err)
	return out
}
func TestMCPIsolationAndCustody(t *testing.T) {
	d := newDemoBridge(t, true)
	s := d.service.Load()
	d.signIn()
	token := d.approve("one")
	v := d.state()
	caller := v.Approved[0]
	var metadata string
	var secret, grant []byte
	must.NoErr(t, s.store.db.QueryRow("SELECT data,secret,token FROM mcp_servers").Scan(&metadata, &secret, &grant))
	exported := d.request("GET", "export", nil, 200)
	if !bytes.Contains(exported, []byte("omitted")) || bytes.Contains(exported, []byte(demoResource)) {
		t.Fatal("portable configuration included remote MCP")
	}
	for _, marker := range []string{demoSecret, "access-first", "refresh-first", token} {
		for _, field := range [][]byte{[]byte(metadata), secret, grant, exported} {
			if bytes.Contains(field, []byte(marker)) {
				t.Fatal("plaintext credential in storage or export")
			}
		}
	}
	if proxyCount(t, s.store, `SELECT count(*) FROM grants WHERE caller=?`, caller) != 0 {
		t.Fatal("MCP entered generic grants")
	}
	d.request("PUT", "callers", map[string]any{"id": caller, "grants": []string{"library"}}, 400)
	d.request("PUT", "callers", map[string]any{"id": caller, "grants": []string{}}, 200)
	if len(d.state().Approved) != 1 {
		t.Fatal("unrelated edit erased MCP approval")
	}
	d.request("POST", "import", map[string]any{"mode": "replace", "yaml": "routes: []\nproviders: {}\n", "preview": true, "revision": s.snap.revision}, 409)
	for _, cfg := range []Config{{Providers: map[string]Provider{"library": {}}}, {Routes: []Route{{Name: "other", LocalPrefix: "/mcp/child/"}}}} {
		if s.mcp.Validate(cfg, "") == nil {
			t.Fatal("MCP collision not rejected")
		}
	}
	d.request("DELETE", "callers", map[string]string{"id": caller}, 200)
	if after := d.state(); len(after.Approved) != 0 || after.Version == v.Version {
		t.Fatal("revocation did not invalidate active review")
	}
	d.request("POST", "mcp/delete", map[string]any{"id": v.ID, "version": v.Version}, 409)
	if other, err := Open(d.opts); err == nil {
		other.Close()
		t.Fatal("concurrent writer opened exclusive MCP state")
	}
	must.NoErr(t, s.Close())
	opts := d.opts
	opts.ConfigFile = filepath.Join(t.TempDir(), "proxy.yaml")
	must.NoErr(t, os.WriteFile(opts.ConfigFile, []byte("routes: []\nproviders: {}\n"), 0600))
	if other, err := Open(opts); err == nil {
		other.Close()
		t.Fatal("operator file overwrote MCP store")
	} else if !strings.Contains(err.Error(), "--config") {
		t.Fatal(err)
	}
	opts = d.opts
	opts.PublicURL = "https://changed.example.com"
	other, err := Open(opts)
	must.NoErr(t, err)
	views, err := other.mcp.Views()
	other.Close()
	if err != nil || len(views) != 1 || views[0].BlockedReason != "origin_changed" {
		t.Fatal("silently rebound registration to different callback")
	}
	key := secretbox.KeyPath(opts.StateDir)
	must.NoErr(t, os.Remove(key))
	if other, err := Open(d.opts); err == nil {
		other.Close()
		t.Fatal("accepted missing custody key")
	}
	if _, err := os.Stat(key); !os.IsNotExist(err) {
		t.Fatal("regenerated custody key on failed read")
	}
}
