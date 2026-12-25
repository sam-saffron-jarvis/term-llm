//go:build !js

package export

import (
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestNativeHTMLExportRetainsGFM(t *testing.T) {
	var output strings.Builder
	markdown := newHTMLExportMarkdown(nil, nil, nil)
	must.NoErr(t, markdown.Convert([]byte("| a |\n|---|\n| b |\n\n~~removed~~"), &output))
	for _, want := range []string{"<table>", "<del>removed</del>"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("native HTML export missing GFM output %q", want)
		}
	}
}
