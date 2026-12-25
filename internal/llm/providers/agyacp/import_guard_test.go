package agyacp

import (
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

// Guard the personal ACP implementation: only the injected launch route
// may configure interception trust, routing, or the shared worker identity.
func TestSafeImportGuard(t *testing.T) {
	files, err := os.ReadDir(".")
	must.NoErr(t, err)
	for _, file := range files {
		if !strings.HasSuffix(file.Name(), ".go") || strings.HasSuffix(file.Name(), "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file.Name(), nil, parser.ImportsOnly)
		must.NoErr(t, err)
		for _, spec := range parsed.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			must.NoErr(t, err)
			for _, forbidden := range []string{"cliwire", "proxyclient", "mitmca", "llm/providers/agyacp/agybound"} {
				prefix := "github.com/term-llm/term-llm/internal/" + forbidden
				if path == prefix || strings.HasPrefix(path, prefix+"/") {
					t.Fatalf("safe provider imports %s", path)
				}
			}
		}
	}
}
