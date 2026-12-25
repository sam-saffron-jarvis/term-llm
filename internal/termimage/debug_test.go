package termimage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestDebugfWritesDebugFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "image-debug.log")
	Debugf(Environment{Debug: true, DebugFile: path}, "hello %s", "world")
	data, err := os.ReadFile(path)
	must.NoErr(t, err, "read debug file")
	if got := string(data); !strings.Contains(got, "[term-llm image] hello world") {
		t.Fatalf("debug file = %q", got)
	}
}
