package proxy

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/exchange"
	"github.com/term-llm/term-llm/internal/app/proxy/moneytimeline"
	"github.com/term-llm/term-llm/internal/app/proxy/secretbox"
	"github.com/term-llm/term-llm/internal/sqliteutil"
)

func testRSAPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func testJSONSigningSecret(t *testing.T, email, kid, extra string) string {
	t.Helper()
	payload := map[string]string{
		"private_key":    testRSAPEM(t),
		"client_email":   email,
		"private_key_id": kid,
		"unrelated":      extra,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestProxyV14StructuredSecretsMigration(t *testing.T) {
	if err := sqliteutil.ValidateMigrations(migrations, 2, schemaVersion, true); err != nil {
		t.Fatal(err)
	}
	st := createProxyV10Fixture(t)
	// Released v13 extends v10 with the v12 rollup objects and v13 grants.client_values.
	const token = "synthetic-v13-grant-token"
	execProxySQL(t, st, moneytimeline.RollupSchemaV12+`
		ALTER TABLE grants ADD COLUMN client_values TEXT NOT NULL DEFAULT '{}';
		PRAGMA user_version=13;
		INSERT INTO secrets(name,value) VALUES('legacy-api','legacy-text-secret');
		INSERT INTO callers(id,name,hash,created) VALUES('legacy','Existing',?,1);
		INSERT INTO grants(caller,route,authority,client_values) VALUES('legacy','api','unchanged','{"X-User":"alice"}');`, hashToken(token))
	ctx := t.Context()
	before, err := sqliteutil.SchemaSignature(ctx, st.db)
	if err != nil {
		t.Fatal(err)
	}
	reject := errors.New("synthetic fault after v14 migration and marker write")
	if err := sqliteutil.WithImmediateMigrationTx(ctx, st.db, func(tx sqliteutil.Executor) error {
		if err := migrateStructuredSecretsV14(tx); err != nil {
			return err
		}
		if _, err := tx.Exec("PRAGMA user_version=14"); err != nil {
			return err
		}
		return reject
	}); !errors.Is(err, reject) {
		t.Fatalf("unexpected rollback result: %v", err)
	}
	after, err := sqliteutil.SchemaSignature(ctx, st.db)
	if err != nil || !reflect.DeepEqual(before, after) || proxyCount(t, st, "PRAGMA user_version") != 13 {
		t.Fatalf("rollback did not restore v13: %v", err)
	}
	if err := st.initialize(); err != nil {
		t.Fatal(err)
	}
	if proxyCount(t, st, "PRAGMA user_version") != schemaVersion {
		t.Fatalf("user_version = %d, want %d", proxyCount(t, st, "PRAGMA user_version"), schemaVersion)
	}
	got, err := sqliteutil.SchemaSignature(ctx, st.db)
	if err != nil {
		t.Fatal(err)
	}
	want, err := sqliteutil.SchemaSignature(ctx, testService(t).store.db)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("fresh and migrated v14 schemas differ: %v", err)
	}
	stored, err := st.materials()
	if err != nil {
		t.Fatal(err)
	}
	if stored["legacy-api"] != (material{Value: "legacy-text-secret"}) {
		t.Fatalf("legacy text secret altered: %+v", stored["legacy-api"])
	}
	if proxyCount(t, st, `SELECT count(*) FROM grants WHERE caller='legacy' AND route='api' AND authority='unchanged' AND client_values='{"X-User":"alice"}'`) != 1 {
		t.Fatal("v14 migration did not preserve existing grant")
	}
}

func TestStructuredSecretsEncryptedAtRestRestartAndKeyProtection(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)

	const marker = "ultra-sensitive-unprojected-value"
	const email = "analytics@project.iam.example"
	jsonVal := testJSONSigningSecret(t, email, "kid-1", marker)
	pemVal := testRSAPEM(t)

	for _, tc := range []map[string]any{
		{"name": "static-key", "value": "plain-api-token"},
		{"name": "sa-json", "value": jsonVal, "format": "json"},
		{"name": "sa-pem", "value": pemVal, "format": "pem"},
	} {
		if rr := adminRequest(s, "PUT", "secrets", tc, cookie, csrf); rr.Code != 200 {
			t.Fatalf("store %v: %d %s", tc["name"], rr.Code, rr.Body.String())
		}
	}

	// Structured secrets must live ONLY in structured_secrets, never in static secrets.
	if n := proxyCount(t, s.store, "SELECT count(*) FROM secrets"); n != 1 {
		t.Fatalf("static secrets count = %d, want 1", n)
	}
	if n := proxyCount(t, s.store, "SELECT count(*) FROM structured_secrets"); n != 2 {
		t.Fatalf("structured secrets count = %d, want 2", n)
	}

	// Neither proxy.db nor proxy.db-wal may contain structured secret plaintext.
	for _, fname := range []string{"proxy.db", "proxy.db-wal"} {
		raw, err := os.ReadFile(filepath.Join(s.opts.StateDir, fname))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, needle := range []string{"BEGIN PRIVATE KEY", email, "kid-1", marker} {
			if bytes.Contains(raw, []byte(needle)) {
				t.Fatalf("%s leaked structured secret plaintext %q", fname, needle)
			}
		}
	}

	// Dedicated key file must exist, be private, and be forbidden via auth_secrets.go.
	keyPath := secretbox.KeyPath(s.opts.StateDir)
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("missing secret custody key: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("secret custody key mode = %v, want 0600", info.Mode().Perm())
	}
	aliasDir := t.TempDir()
	forbiddenPaths := []string{keyPath}
	sym := filepath.Join(aliasDir, "key-symlink")
	if err := os.Symlink(keyPath, sym); err == nil {
		forbiddenPaths = append(forbiddenPaths, sym)
	}
	hard := filepath.Join(aliasDir, "key-hardlink")
	if err := os.Link(keyPath, hard); err == nil {
		forbiddenPaths = append(forbiddenPaths, hard)
	}
	for _, p := range forbiddenPaths {
		cfg := Config{Secrets: map[string]SecretRef{"stolen": {File: p}}}
		if _, err := s.resolveSecrets(cfg, nil, true); err == nil {
			t.Fatalf("auth_secrets allowed reading custody key via %s", p)
		}
	}

	// Inspect GET /state secret metadata.
	rr := adminRequest(s, "GET", "state", nil, cookie, csrf)
	if rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "PRIVATE KEY") || strings.Contains(rr.Body.String(), marker) || strings.Contains(rr.Body.String(), email) {
		t.Fatalf("state response leaked structured secret material: %s", rr.Body.String())
	}
	var state struct {
		Secrets []struct {
			Name         string   `json:"name"`
			Source       string   `json:"source"`
			Format       string   `json:"format"`
			KeyFields    []string `json:"key_fields"`
			PublicFields []string `json:"public_fields"`
			Exchanges    []string `json:"exchanges"`
		} `json:"secrets"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	byName := map[string]int{}
	for i, sec := range state.Secrets {
		byName[sec.Name] = i
	}
	if sec := state.Secrets[byName["static-key"]]; sec.Format != "text" || len(sec.KeyFields) != 0 || len(sec.PublicFields) != 0 {
		t.Fatalf("unexpected text secret metadata: %+v", sec)
	}
	if sec := state.Secrets[byName["sa-json"]]; sec.Format != "json" || !slices.Equal(sec.KeyFields, []string{"private_key"}) || !slices.Equal(sec.PublicFields, []string{"client_email", "private_key_id"}) {
		t.Fatalf("unexpected json secret metadata: %+v", sec)
	}
	if sec := state.Secrets[byName["sa-pem"]]; sec.Format != "pem" || len(sec.KeyFields) != 0 || len(sec.PublicFields) != 0 {
		t.Fatalf("unexpected pem secret metadata: %+v", sec)
	}

	// Restart preserves decrypted structured secrets and legacy text secrets.
	opts := s.opts
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(opts)
	if err != nil {
		t.Fatalf("reopen with custody key failed: %v", err)
	}
	if reopened.snap.secrets["static-key"] != (material{Value: "plain-api-token"}) ||
		reopened.snap.secrets["sa-json"] != (material{Value: jsonVal, Format: "json"}) ||
		reopened.snap.secrets["sa-pem"] != (material{Value: pemVal, Format: "pem"}) {
		reopened.Close()
		t.Fatal("reopened secrets did not match stored values/formats")
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	// Deleting the custody key must fail closed on startup and never synthesize a new key.
	savedKey, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	if failed, err := Open(opts); err == nil {
		failed.Close()
		t.Fatal("startup succeeded despite missing secret custody key")
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatalf("startup recreated missing custody key: %v", err)
	}

	// World-readable key must also fail closed on startup.
	if err := os.WriteFile(keyPath, savedKey, 0600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(keyPath, 0644); err != nil {
			t.Fatal(err)
		}
		if failed, err := Open(opts); err == nil {
			failed.Close()
			t.Fatal("startup accepted world-readable secret custody key")
		}
		if err := os.Chmod(keyPath, 0600); err != nil {
			t.Fatal(err)
		}
	}
	recovered, err := Open(opts)
	if err != nil {
		t.Fatalf("startup failed after restoring custody key: %v", err)
	}
	recovered.Close()
}

func TestStructuredSecretsRejectDowngradeAndFormatMutations(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)

	json1 := testJSONSigningSecret(t, "a@example.iam", "k1", "x")
	json2 := testJSONSigningSecret(t, "a@example.iam", "k2", "y")
	pem1 := testRSAPEM(t)

	for _, body := range []map[string]any{
		{"name": "sa-json", "value": json1, "format": "json"},
		{"name": "sa-pem", "value": pem1, "format": "pem"},
		{"name": "api-text", "value": "static-token"},
	} {
		if rr := adminRequest(s, "PUT", "secrets", body, cookie, csrf); rr.Code != 200 {
			t.Fatalf("seed %v: %d %s", body["name"], rr.Code, rr.Body.String())
		}
	}

	for _, tc := range []struct {
		label string
		body  map[string]any
		want  int
	}{
		{"explicit json->text downgrade", map[string]any{"name": "sa-json", "value": "plain", "format": "text", "replace": true}, 409},
		{"implicit json->text downgrade with omitted format", map[string]any{"name": "sa-json", "value": "plain", "replace": true}, 400},
		{"json->pem in-place mutation", map[string]any{"name": "sa-json", "value": pem1, "format": "pem", "replace": true}, 409},
		{"explicit pem->text downgrade", map[string]any{"name": "sa-pem", "value": "plain", "format": "text", "replace": true}, 409},
		{"text->json in-place mutation", map[string]any{"name": "api-text", "value": json1, "format": "json", "replace": true}, 409},
		{"invalid format on create", map[string]any{"name": "bad-fmt", "value": "plain", "format": "pkcs12"}, 400},
		{"invalid json value", map[string]any{"name": "bad-json", "value": `{"client_email":"no-key"}`, "format": "json"}, 400},
		{"invalid pem value", map[string]any{"name": "bad-pem", "value": "not-a-pem", "format": "pem"}, 400},
	} {
		rr := adminRequest(s, "PUT", "secrets", tc.body, cookie, csrf)
		if rr.Code != tc.want {
			t.Fatalf("%s: status %d, want %d (%s)", tc.label, rr.Code, tc.want, rr.Body.String())
		}
	}

	// Replacing a json secret with omitted format and valid json preserves json custody.
	if rr := adminRequest(s, "PUT", "secrets", map[string]any{"name": "sa-json", "value": json2, "replace": true}, cookie, csrf); rr.Code != 200 {
		t.Fatalf("omitted-format json rotation failed: %d %s", rr.Code, rr.Body.String())
	}
	if got := s.snap.secrets["sa-json"]; got.Format != "json" || got.Value != json2 {
		t.Fatalf("rotated json secret lost format or value: format=%q", got.Format)
	}
	if n := proxyCount(t, s.store, "SELECT count(*) FROM secrets WHERE name='sa-json'"); n != 0 {
		t.Fatal("rotated json secret appeared in static secrets table")
	}

	// resolveSecrets rejects declared format mismatches against stored secrets.
	stored, err := s.store.materials()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		ref  SecretRef
	}{
		{"sa-json", SecretRef{Stored: "sa-json", Format: "text"}},
		{"sa-json", SecretRef{Stored: "sa-json", Format: "pem"}},
		{"api-text", SecretRef{Stored: "api-text", Format: "json"}},
	} {
		cfg := Config{Secrets: map[string]SecretRef{tc.name: tc.ref}}
		if _, err := s.resolveSecrets(cfg, stored, false); err == nil {
			t.Fatalf("resolveSecrets accepted format mismatch %s -> %+v", tc.name, tc.ref)
		}
	}
}

func TestStructuredSecretAtomicGrantRebindRollbackAndFileMode(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)

	jsonA := testJSONSigningSecret(t, "identity-a@example.iam", "k1", "extra-a")
	jsonB := testJSONSigningSecret(t, "identity-b@example.iam", "k2", "extra-b")

	if rr := adminRequest(s, "PUT", "secrets", map[string]any{"name": "sa", "value": jsonA, "format": "json"}, cookie, csrf); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	ex := exchange.Config{
		Type: "oauth2_jwt_bearer", Secret: "sa",
		TokenURL: "https://issuer.example/token", AllowedOrigin: "https://api.example",
		Signing: exchange.Signing{Algorithm: "RS256", KeyField: "private_key", Kid: &exchange.Field{Field: "private_key_id"}},
		Claims:  exchange.Claims{IssuerField: "client_email", Audience: "https://issuer.example"},
	}
	if rr := adminRequest(s, "PUT", "exchanges", map[string]any{"revision": s.snap.revision, "name": "ex", "exchange": ex}, cookie, csrf); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	// Secret referenced by an exchange cannot be deleted even before any relay uses the exchange.
	if rr := adminRequest(s, "DELETE", "secrets", map[string]any{"name": "sa"}, cookie, csrf); rr.Code != 409 {
		t.Fatalf("deleted exchange-referenced secret: %d %s", rr.Code, rr.Body.String())
	}
	// State lists exchange usage on the secret.
	stateResp := adminRequest(s, "GET", "state", nil, cookie, csrf)
	if !strings.Contains(stateResp.Body.String(), `"exchanges":["ex"]`) {
		t.Fatalf("state missing secret exchange reference: %s", stateResp.Body.String())
	}

	cfg := relayConfig("https://api.example/v1")
	cfg.Routes[0].SetHeaders = map[string]HeaderRule{"Authorization": {Exchange: "ex", Prefix: "Bearer "}}
	if rr := adminRequest(s, "PUT", "config", map[string]any{"revision": s.snap.revision, "routes": cfg.Routes, "providers": cfg.Providers}, cookie, csrf); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	tok := caller(t, s, "relay-route")

	// Inject a SQLite fault while moving grants to the new identity: rotation MUST roll back both secret and grants atomically.
	revBefore := s.snap.revision
	execProxySQL(t, s.store, `CREATE TRIGGER block_grant_rebind BEFORE UPDATE ON grants BEGIN SELECT RAISE(FAIL, 'synthetic rebind fault'); END;`)
	if rr := adminRequest(s, "PUT", "secrets", map[string]any{"name": "sa", "value": jsonB, "format": "json", "replace": true}, cookie, csrf); rr.Code != 503 {
		t.Fatalf("expected 503 on atomic rebind failure, got %d %s", rr.Code, rr.Body.String())
	}
	if s.snap.revision != revBefore || s.snap.secrets["sa"].Value != jsonA {
		t.Fatal("failed atomic rotation mutated active snapshot")
	}
	if _, err := s.store.authorize(tok, s.snap.routes[0]); err != nil {
		t.Fatalf("failed atomic rotation lost original grant: %v", err)
	}
	storedAfterFail, err := s.store.materials()
	if err != nil || storedAfterFail["sa"].Value != jsonA {
		t.Fatalf("failed atomic rotation persisted new secret without its grants: %v", err)
	}

	// Remove fault and retry: secret updates and the grant moves with it.
	execProxySQL(t, s.store, `DROP TRIGGER block_grant_rebind`)
	if rr := adminRequest(s, "PUT", "secrets", map[string]any{"name": "sa", "value": jsonB, "format": "json", "replace": true}, cookie, csrf); rr.Code != 200 {
		t.Fatalf("retry rotation failed: %d %s", rr.Code, rr.Body.String())
	}
	if s.snap.exchanges["ex"].Status().Issuer != "identity-b@example.iam" {
		t.Fatal("rotation did not change the exchange identity; test is not exercising rebinding")
	}
	if _, err := s.store.authorize(tok, s.snap.routes[0]); err != nil {
		t.Fatalf("identity-changing rotation dropped the client's grant: %v", err)
	}

	// File-mode structured secret validation and non-reload on stored rotation.
	t.Run("file mode structured secrets", func(t *testing.T) {
		dir := t.TempDir()
		fileSA := filepath.Join(dir, "file-sa.json")
		if err := os.WriteFile(fileSA, []byte(jsonA), 0600); err != nil {
			t.Fatal(err)
		}
		badFile := filepath.Join(dir, "bad-sa.json")
		if err := os.WriteFile(badFile, []byte(`{"client_email":"missing-key"}`), 0600); err != nil {
			t.Fatal(err)
		}
		fs := testService(t)
		fCookie, fCSRF := loginAdmin(t, fs)
		if rr := adminRequest(fs, "PUT", "secrets", map[string]any{"name": "stored-sa", "value": jsonA, "format": "json"}, fCookie, fCSRF); rr.Code != 200 {
			t.Fatal(rr.Code, rr.Body.String())
		}
		if _, err := fs.resolveSecrets(Config{Secrets: map[string]SecretRef{"bad": {File: badFile, Format: "json"}}}, nil, true); err == nil {
			t.Fatal("accepted invalid structured JSON file secret")
		}
		fs.opts.ConfigFile = filepath.Join(dir, "proxy.yaml")
		fileCfg := Config{
			Secrets: map[string]SecretRef{
				"file-sa":   {File: fileSA, Format: "json"},
				"stored-sa": {Stored: "stored-sa", Format: "json"},
			},
		}
		stored, err := fs.store.materials()
		if err != nil {
			t.Fatal(err)
		}
		mats, err := fs.resolveSecrets(fileCfg, stored, true)
		if err != nil || mats["file-sa"].Format != "json" || mats["stored-sa"].Format != "json" {
			t.Fatalf("resolveSecrets file mode: %v", err)
		}
		snap, err := compile(fileCfg, fs.snap.revision+1, mats)
		if err != nil {
			t.Fatal(err)
		}
		fs.snap = snap
		// Overwrite file on disk; rotating stored-sa must NOT reload file-sa or lose its format.
		if err := os.WriteFile(fileSA, []byte(jsonB), 0600); err != nil {
			t.Fatal(err)
		}
		if rr := adminRequest(fs, "PUT", "secrets", map[string]any{"name": "file-sa", "value": jsonB, "format": "json", "replace": true}, fCookie, fCSRF); rr.Code != 409 {
			t.Fatalf("allowed API edit of file secret: %d %s", rr.Code, rr.Body.String())
		}
		if rr := adminRequest(fs, "PUT", "secrets", map[string]any{"name": "stored-sa", "value": jsonB, "format": "json", "replace": true}, fCookie, fCSRF); rr.Code != 200 {
			t.Fatalf("stored-sa rotation in file mode failed: %d %s", rr.Code, rr.Body.String())
		}
		if fs.snap.secrets["file-sa"] != (material{Value: jsonA, Format: "json"}) {
			t.Fatal("stored rotation implicitly reloaded or altered file-backed structured secret")
		}
		if fs.snap.secrets["stored-sa"] != (material{Value: jsonB, Format: "json"}) {
			t.Fatal("stored-sa rotation did not update active snapshot")
		}
	})
}
