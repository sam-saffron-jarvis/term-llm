package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestEditFileTool_ElidedWhitespacePreservesFollowingLine(t *testing.T) {
	const content = "\topen(1,\n\t\t2)\n\tclose()\nkeep()\n"
	for _, tc := range []struct {
		name    string
		oldText string
	}{
		{"exact indentation", "\topen(<<<elided>>>\tclose()"},
		{"spaces for tab", "\topen(<<<elided>>>    close()"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sample.txt")
			must.NoErr(t, os.WriteFile(path, []byte(content), 0o600))

			args, err := json.Marshal(EditFileArgs{
				Path:    path,
				OldText: tc.oldText,
				NewText: "\tcall(3)",
			})
			must.NoErr(t, err)

			out, err := NewEditFileTool(nil).Execute(context.Background(), args)
			must.NoErr(t, err)
			if out.IsError {
				t.Fatalf("Execute returned tool error: %q", out.Content)
			}

			got, err := os.ReadFile(path)
			must.NoErr(t, err)
			if want := "\tcall(3)\nkeep()\n"; string(got) != want {
				t.Fatalf("file = %q, want %q", got, want)
			}
		})
	}
}
