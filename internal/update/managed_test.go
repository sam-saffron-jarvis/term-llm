package update

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func writeManagedMarker(t *testing.T, executable, content string) {
	t.Helper()
	must.NoErr(t, os.WriteFile(executable+ManagedMarkerSuffix, []byte(content), 0o644), "write marker")
}

func TestManagedUpgradeRefusalBlocksMarkerOwner(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "term-llm")
	must.NoErr(t, os.WriteFile(executable, []byte("binary"), 0o755))
	writeManagedMarker(t, executable,
		`{"schema_version":1,"owner":"term-llm macOS companion","update_hint":"Update it from the app."}`)

	err := managedUpgradeRefusal(executable)
	if err == nil {
		t.Fatal("expected a managed install to refuse self-upgrade")
	}
	message := err.Error()
	if !strings.Contains(message, "term-llm macOS companion") {
		t.Fatalf("error does not name the owner: %q", message)
	}
	if !strings.Contains(message, "Update it from the app.") {
		t.Fatalf("error does not carry the update hint: %q", message)
	}
}

func TestManagedUpgradeRefusalResolvesSymlink(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "term-llm")
	must.NoErr(t, os.WriteFile(executable, []byte("binary"), 0o755))
	writeManagedMarker(t, executable, `{"schema_version":1,"owner":"app installer"}`)
	link := filepath.Join(dir, "link")
	must.NoErr(t, os.Symlink(executable, link))
	if err := managedUpgradeRefusal(link); err == nil {
		t.Fatal("a symlink to a managed binary must still refuse self-upgrade")
	}
}

func TestManagedUpgradeRefusalAllowsUnmanagedBinary(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "term-llm")
	must.NoErr(t, os.WriteFile(executable, []byte("binary"), 0o755))
	must.NoErr(t, managedUpgradeRefusal(executable), "unmanaged binary should be upgradable")
}

func TestManagedUpgradeRefusalStillBlocksUnreadableMarker(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "term-llm")
	must.NoErr(t, os.WriteFile(executable, []byte("binary"), 0o755))
	writeManagedMarker(t, executable, "not json")
	err := managedUpgradeRefusal(executable)
	if err == nil {
		t.Fatal("a corrupt marker must not silently enable self-upgrade")
	}
	if !strings.Contains(err.Error(), "external installer") {
		t.Fatalf("corrupt marker should still name an owner generically: %q", err.Error())
	}
}
