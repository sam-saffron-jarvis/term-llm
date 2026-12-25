package pairing

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestGrantCacheSeesEveryOnDiskChange(t *testing.T) {
	_, device, clock := newTestHost(t)
	dir := t.TempDir() + "/private"
	must.NoErr(t, ensurePrivateDir(dir))
	path := dir + "/grants.json"
	store, err := OpenGrantStore(path)
	must.NoErr(t, err)
	grant := func(n byte) Grant {
		return Grant{DeviceID: B64(bytes.Repeat([]byte{n}, DeviceIDSize)).String(), Scope: ScopeWebV1, BasePath: "/", DeviceName: "phone-" + string('a'+n), DeviceKey: B64(device.PublicKey()), ReconnectCapabilityHash: make(B64, sha256.Size), PairedAt: clock.nowTime}
	}
	a, b := grant(1), grant(2)
	for _, g := range []Grant{a, b} {
		must.NoErr(t, store.Add(g))
	}
	old := time.Now().Add(-time.Hour)
	age := func() {
		t.Helper()
		must.NoErr(t, os.Chtimes(path, old, old))
	}
	loads := 0
	testHookAfterLstat = func(string) { loads++ }
	t.Cleanup(func() { testHookAfterLstat = nil })
	authorized := func(id string) bool {
		_, err := store.Authorize(id, device.PublicKey())
		return err == nil
	}

	age()
	for range 5 {
		if !authorized(a.DeviceID) {
			t.Fatal("active grant denied")
		}
	}
	if loads != 1 {
		t.Fatalf("unchanged grants file read %d times, want 1", loads)
	}

	// Another process revokes; even a restored old mtime cannot hide it.
	other, err := OpenGrantStore(path)
	must.NoErr(t, err)
	must.NoErr(t, other.Revoke(a.DeviceID, clock.nowTime))
	age()
	if authorized(a.DeviceID) {
		t.Fatal("external revocation was served from cache")
	}

	// Same size and mtime, new file: the swap is still detected.
	data, err := os.ReadFile(path)
	must.NoErr(t, err)
	swapped := bytes.Replace(data, []byte(b.DeviceID), []byte(grant(3).DeviceID), 1)
	if len(swapped) != len(data) || bytes.Equal(swapped, data) {
		t.Fatal("test fixture did not swap one same-length device")
	}
	must.NoErr(t, writePrivateFile(path, swapped))
	age()
	if authorized(b.DeviceID) || !authorized(grant(3).DeviceID) {
		t.Fatal("replaced grants file was served from cache")
	}

	// A file modified just before it was read is never trusted from cache.
	must.NoErr(t, other.SetManageMCP(grant(3).DeviceID, true))
	loads = 0
	for range 3 {
		authorized(grant(3).DeviceID)
	}
	if loads != 3 {
		t.Fatalf("racily fresh grants file read %d times, want 3", loads)
	}
	must.NoErr(t, other.Remove(grant(3).DeviceID))
	if _, err := store.Authorize(grant(3).DeviceID, device.PublicKey()); !errors.Is(err, ErrGrantNotFound) {
		t.Fatalf("removed grant: %v", err)
	}
}
