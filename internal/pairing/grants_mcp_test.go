package pairing

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestManageMCPLegacyAndNewGrants(t *testing.T) {
	host, device, clock := newTestHost(t)
	store := host.Grants()
	legacy := Grant{DeviceID: B64(bytes.Repeat([]byte{1}, DeviceIDSize)).String(), Scope: ScopeWebV1, BasePath: "/", DeviceKey: B64(device.PublicKey()), ReconnectCapabilityHash: make(B64, sha256.Size), PairedAt: clock.nowTime}
	// A version-1 grants file written before manage_mcp existed.
	must.NoErr(t, store.update(func(f *grantFile) error { f.Grants = []Grant{legacy}; return nil }))
	other := legacy
	other.DeviceID = B64(bytes.Repeat([]byte{2}, DeviceIDSize)).String()
	other.ManageMCP = true
	must.NoErr(t, store.Add(other))
	check := func(id string, want bool) {
		t.Helper()
		reopened, err := OpenGrantStore(store.Path())
		must.NoErr(t, err)
		g, err := reopened.Authorize(id, device.PublicKey())
		if err != nil || g.ManageMCP != want {
			t.Fatalf("grant %s: permission %v, err %v; want %v", id, g.ManageMCP, err, want)
		}
	}
	check(legacy.DeviceID, false)
	check(other.DeviceID, false)
	for _, enabled := range []bool{true, false} {
		must.NoErr(t, store.SetManageMCP(legacy.DeviceID, enabled))
		check(legacy.DeviceID, enabled)
		check(other.DeviceID, false)
	}
	must.NoErr(t, store.Revoke(legacy.DeviceID, clock.nowTime))
	if err := store.SetManageMCP(legacy.DeviceID, true); !errors.Is(err, ErrGrantNotFound) {
		t.Fatalf("changed revoked grant: %v", err)
	}
}
