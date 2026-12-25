package clipboard

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestMacGIFCopyUsesBinaryStdin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stand-in for osascript")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("CAPTURE", filepath.Join(dir, "out"))
	// Never touch the system pasteboard, even when running on a Mac.
	const script = `#!/bin/sh
case "$4" in
  *com.compuserve.gif*) /bin/cat > "$CAPTURE" ;;
  *) exit 1 ;;
esac
`
	path := filepath.Join(dir, "osascript")
	must.NoErr(t, os.WriteFile(path, []byte(script), 0700))
	data := []byte("GIF89a\x00\xff\x00\n")
	must.NoErr(t, copyGIFMacOS(data))
	got, err := os.ReadFile(os.Getenv("CAPTURE"))
	must.NoErr(t, err)
	if !bytes.Equal(got, data) {
		t.Fatal("GIF bytes changed")
	}
	must.NoErr(t, os.Remove(path))
	if err := copyGIFMacOS(data); err == nil {
		t.Fatal("reported success without a pasteboard writer")
	}
}
