package secretbox

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/term-llm/term-llm/internal/fileprivacy"
	"github.com/term-llm/term-llm/internal/testutil/must"
	_ "modernc.org/sqlite"
)

func privateStateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	must.NoErr(t, fileprivacy.MkdirAll(dir))
	return dir
}

func TestFormatHelpers(t *testing.T) {
	for _, tc := range []struct {
		in         string
		want       string
		structured bool
		ok         bool
	}{
		{"", FormatText, false, true},
		{"text", FormatText, false, true},
		{"json", FormatJSON, true, true},
		{"pem", FormatPEM, true, true},
		{"yaml", "", false, false},
		{"JSON", "", false, false},
	} {
		got, err := NormalizeFormat(tc.in)
		if (err == nil) != tc.ok {
			t.Fatalf("NormalizeFormat(%q): err=%v want ok=%v", tc.in, err, tc.ok)
		}
		if err == nil && (got != tc.want || IsStructured(got) != tc.structured) {
			t.Fatalf("NormalizeFormat(%q) = %q (structured=%v)", tc.in, got, IsStructured(got))
		}
	}
	if KeyPath("") != "" {
		t.Fatal("empty dir should yield empty KeyPath")
	}
	if got := KeyPath("/tmp/state"); got != filepath.Join("/tmp/state", KeyFileName) {
		t.Fatalf("KeyPath = %q", got)
	}
}

func TestBoxSealOpenNonceUniquenessAndAAD(t *testing.T) {
	dir := privateStateDir(t)
	box := New(dir)
	must.NoErr(t, box.ValidateExisting())
	if _, err := os.Stat(KeyPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("ValidateExisting unexpectedly created key file: %v", err)
	}

	// Opening before a key exists must fail closed and never create a key.
	if _, err := box.Open("sa", FormatJSON, make([]byte, 64)); err == nil {
		t.Fatal("Open succeeded without key file")
	}
	if _, err := os.Stat(KeyPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("Open created key file on missing key: %v", err)
	}

	const secretValue = `{"private_key":"fixture-pem-material","client_email":"sa@example.iam"}`
	ct1, err := box.Seal("sa", FormatJSON, secretValue)
	must.NoErr(t, err)
	ct2, err := box.Seal("sa", FormatJSON, secretValue)
	must.NoErr(t, err)
	if bytes.Equal(ct1, ct2) {
		t.Fatal("repeated Seal reused nonce / produced identical ciphertext")
	}
	if bytes.Contains(ct1, []byte("fixture-pem-material")) || bytes.Contains(ct1, []byte("client_email")) {
		t.Fatal("ciphertext contains plaintext")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != KeyFileName {
		t.Fatalf("unexpected files in state dir: %v %v", entries, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(KeyPath(dir))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("key file permissions not 0600: %v %v", info, err)
		}
	}

	// Reopen with a fresh Box instance.
	reopened := New(dir)
	must.NoErr(t, reopened.ValidateExisting())
	got, err := reopened.Open("sa", FormatJSON, ct1)
	if err != nil || got != secretValue {
		t.Fatalf("reopened Open = %q, %v", got, err)
	}

	// Tampering with AAD (name or format), version byte, ciphertext, or truncation must fail closed.
	badCases := []struct {
		label  string
		name   string
		format string
		ct     []byte
	}{
		{"wrong name", "other", FormatJSON, ct1},
		{"wrong format", "sa", FormatPEM, ct1},
		{"text format", "sa", FormatText, ct1},
		{"bad version", "sa", FormatJSON, append([]byte{2}, ct1[1:]...)},
		{"truncated", "sa", FormatJSON, ct1[:10]},
	}
	flipped := append([]byte(nil), ct1...)
	flipped[len(flipped)-1] ^= 0x01
	badCases = append(badCases, struct {
		label  string
		name   string
		format string
		ct     []byte
	}{"flipped tag bit", "sa", FormatJSON, flipped})

	for _, tc := range badCases {
		if _, err := reopened.Open(tc.name, tc.format, tc.ct); err == nil {
			t.Fatalf("tamper case %q unexpectedly decrypted", tc.label)
		} else if strings.Contains(err.Error(), "fixture-pem-material") {
			t.Fatalf("error leaked plaintext: %v", err)
		}
	}

	// Different key must fail decryption.
	otherBox := New(privateStateDir(t))
	must.NoErr(t, must.ErrOf(otherBox.Seal("other", FormatPEM, "pem-body")))
	if _, err := otherBox.Open("sa", FormatJSON, ct1); err == nil {
		t.Fatal("wrong key decrypted ciphertext")
	}
}

func TestBoxConcurrentKeyPublish(t *testing.T) {
	dir := privateStateDir(t)
	const n = 8
	cts := make([][]byte, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := range n {
		go func(i int) {
			defer wg.Done()
			b := New(dir)
			cts[i], errs[i] = b.Seal("sa", FormatPEM, "pem-material")
		}(i)
	}
	wg.Wait()
	reader := New(dir)
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("goroutine %d failed: %v", i, errs[i])
		}
		got, err := reader.Open("sa", FormatPEM, cts[i])
		if err != nil || got != "pem-material" {
			t.Fatalf("goroutine %d ciphertext unreadable: %q %v", i, got, err)
		}
	}
}

func TestBoxKeyHardeningRejectsUnsafeFiles(t *testing.T) {
	t.Run("corrupt key never replaced", func(t *testing.T) {
		dir := privateStateDir(t)
		path := KeyPath(dir)
		must.NoErr(t, os.WriteFile(path, []byte("not-a-valid-key"), 0600))
		b := New(dir)
		if err := b.ValidateExisting(); err == nil {
			t.Fatal("accepted corrupt key file")
		}
		if _, err := b.Seal("sa", FormatPEM, "pem"); err == nil {
			t.Fatal("Seal replaced corrupt key file")
		}
		raw, err := os.ReadFile(path)
		if err != nil || string(raw) != "not-a-valid-key" {
			t.Fatalf("corrupt key file was overwritten: %q %v", raw, err)
		}
	})
	t.Run("symlink key never followed or replaced", func(t *testing.T) {
		dir := privateStateDir(t)
		target := filepath.Join(t.TempDir(), "elsewhere")
		must.NoErr(t, os.WriteFile(target, []byte("untouched"), 0600))
		if err := os.Symlink(target, KeyPath(dir)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		b := New(dir)
		if err := b.ValidateExisting(); err == nil {
			t.Fatal("accepted symlink key file")
		}
		if _, err := b.Seal("sa", FormatPEM, "pem"); err == nil {
			t.Fatal("Seal used or replaced symlink key file")
		}
	})
	t.Run("world-readable key rejected", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows privacy uses ACLs")
		}
		dir := privateStateDir(t)
		b := New(dir)
		must.NoErr(t, must.ErrOf(b.Seal("sa", FormatPEM, "pem")))
		must.NoErr(t, os.Chmod(KeyPath(dir), 0644))
		reopened := New(dir)
		if err := reopened.ValidateExisting(); err == nil {
			t.Fatal("accepted world-readable key file")
		}
		if _, err := reopened.Seal("sa", FormatPEM, "pem2"); err == nil {
			t.Fatal("Seal accepted world-readable key file")
		}
	})
	t.Run("nil box or empty dir rejected", func(t *testing.T) {
		var nilBox *Box
		if _, err := nilBox.Seal("sa", FormatPEM, "pem"); err == nil {
			t.Fatal("nil Box sealed")
		}
		if _, err := nilBox.Open("sa", FormatPEM, make([]byte, 64)); err == nil {
			t.Fatal("nil Box opened")
		}
	})
}

func TestStoreCustodyAndDowngradeGuards(t *testing.T) {
	dir := privateStateDir(t)
	box := New(dir)
	db, err := sql.Open("sqlite", ":memory:")
	must.NoErr(t, err)
	defer db.Close()
	must.NoErr(t, must.ErrOf(db.Exec("CREATE TABLE secrets (name TEXT PRIMARY KEY, value TEXT NOT NULL);"+SchemaV14)))

	runTx := func(fn func(*sql.Tx) error) error {
		tx, err := db.Begin()
		must.NoErr(t, err)
		defer tx.Rollback()
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit()
	}

	// Write text secret and structured JSON secret.
	must.NoErr(t, runTx(func(tx *sql.Tx) error { return WriteTextTx(tx, "api", "static-key", false) }))
	ct, err := box.Seal("sa", FormatJSON, `{"k":"v"}`)
	must.NoErr(t, err)
	must.NoErr(t, runTx(func(tx *sql.Tx) error { return WriteStructuredTx(tx, "sa", FormatJSON, ct, false) }))

	// Structured secret must NOT exist in legacy secrets table.
	var textCount int
	if err := db.QueryRow("SELECT count(*) FROM secrets WHERE name='sa'").Scan(&textCount); err != nil || textCount != 0 {
		t.Fatalf("structured secret leaked into static secrets table: count=%d err=%v", textCount, err)
	}

	// Downgrade and cross-type replacement must fail at the storage layer.
	if err := runTx(func(tx *sql.Tx) error { return WriteTextTx(tx, "sa", "downgraded", true) }); err == nil {
		t.Fatal("WriteTextTx downgraded structured secret to text")
	}
	if err := runTx(func(tx *sql.Tx) error { return WriteTextTx(tx, "sa", "downgraded", false) }); err == nil {
		t.Fatal("WriteTextTx inserted duplicate name alongside structured secret")
	}
	ctPEM, err := box.Seal("sa", FormatPEM, "pem-body")
	must.NoErr(t, err)
	if err := runTx(func(tx *sql.Tx) error { return WriteStructuredTx(tx, "sa", FormatPEM, ctPEM, true) }); err == nil {
		t.Fatal("WriteStructuredTx allowed in-place json->pem format change")
	}
	ctAPI, err := box.Seal("api", FormatJSON, `{"k":"v"}`)
	must.NoErr(t, err)
	if err := runTx(func(tx *sql.Tx) error { return WriteStructuredTx(tx, "api", FormatJSON, ctAPI, true) }); err == nil {
		t.Fatal("WriteStructuredTx replaced static text secret")
	}

	// Same-format rotation succeeds.
	ct2, err := box.Seal("sa", FormatJSON, `{"k":"v2"}`)
	must.NoErr(t, err)
	must.NoErr(t, runTx(func(tx *sql.Tx) error { return WriteStructuredTx(tx, "sa", FormatJSON, ct2, true) }))
	all, err := LoadAll(db, box)
	must.NoErr(t, err)
	if all["api"] != (Entry{Value: "static-key"}) {
		t.Fatalf("unexpected text entry: %+v", all["api"])
	}
	if all["sa"] != (Entry{Value: `{"k":"v2"}`, Format: FormatJSON}) {
		t.Fatalf("unexpected structured entry: %+v", all["sa"])
	}

	// Tampered DB with duplicate name in both tables fails closed on LoadAll.
	must.NoErr(t, must.ErrOf(db.Exec("INSERT INTO secrets(name,value) VALUES('sa','tampered')")))
	if _, err := LoadAll(db, box); err == nil {
		t.Fatal("LoadAll accepted duplicate secret across tables")
	}
	must.NoErr(t, runTx(func(tx *sql.Tx) error { return DeleteTx(tx, "sa") }))
	all, err = LoadAll(db, box)
	if err != nil || len(all) != 1 || all["api"].Value != "static-key" {
		t.Fatalf("after DeleteTx: %+v %v", all, err)
	}
}
