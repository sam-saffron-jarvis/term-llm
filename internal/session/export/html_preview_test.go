package export

import (
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/share"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestInteractiveHTMLIsNotIncludedInExports(t *testing.T) {
	const ref = "0123456789abcdef0123456789abcdef"
	item := core.MediaArtifact{Reference: ref, MediaType: "text/html", SourcePath: "/private/filter.html", Name: "filter.html"}
	opts := Options{Media: []core.MediaArtifact{item}, IncludeAudio: true}
	text := "Try this:\n\n![Filter example](term-llm-media://" + ref + ")"
	msgs := []session.Message{{Role: core.RoleAssistant, TextContent: text, Parts: []core.Part{{Type: core.PartText, Text: text}}}}
	sess := &session.Session{ID: "demo"}
	html, err := ToHTML(sess, msgs, opts)
	must.NoErr(t, err)
	for _, output := range []string{html, ToMarkdown(sess, msgs, opts), replaceHTMLMediaReferences(text, map[string]htmlMediaReference{ref: {artifact: item}}, newExportImages(opts))} {
		if !strings.Contains(output, share.OmittedHTMLPreview) || strings.Contains(output, ref) || strings.Contains(output, item.SourcePath) || strings.Contains(output, "<iframe") {
			t.Fatal("expected text-only HTML preview placeholder")
		}
	}
}
