//go:build !js

package tool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type legacyTextCell struct{ core.CodeModeCell }

func (legacyTextCell) Names() []string                      { return nil }
func (legacyTextCell) Close()                               {}
func (legacyTextCell) Outcomes() []core.CodeModeCallOutcome { return nil }

func TestLegacyTextEmissionsSeparated(t *testing.T) {
	for _, tc := range []struct {
		name, code, want string
	}{
		{"adjacent", `text('one'); text('two')`, "one\ntwo"},
		{"trailing newline", `text('one\n'); text('two')`, "one\ntwo"},
		{"explicit blank line", `text('one\n\n'); text('two\n')`, "one\n\ntwo\n"},
		{"leading newline", `text('one'); text('\ntwo')`, "one\ntwo"},
		{"empty", `text(''); text('one'); text(''); text('two'); text('')`, "one\ntwo"},
		{"JSON and return", `text({a:1}); return [2,3]`, "{\"a\":1}\n[2,3]"},
		{"HTML characters", `text('left<right && right>left')`, "left<right && right>left"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := core.ContextWithCodeModeCell(context.Background(), legacyTextCell{})
			args, err := json.Marshal(map[string]string{"code": tc.code})
			must.NoErr(t, err)
			output, err := New().Execute(ctx, args)
			must.NoErr(t, err)
			if output.IsError || len(output.ContentParts) == 0 {
				t.Fatalf("legacy cell failed: %+v", output)
			}
			emissions := output.ContentParts[:len(output.ContentParts)-1]
			if got := core.ToolResultTextContent(&core.ToolResult{ContentParts: emissions}); got != tc.want {
				t.Fatalf("flattened text = %q, want %q", got, tc.want)
			}
			if strings.Contains(output.Content, `\u003c`) || strings.Contains(output.Content, `\u003e`) || strings.Contains(output.Content, `\u0026`) {
				t.Fatalf("legacy envelope HTML-escaped output: %s", output.Content)
			}
		})
	}
}

type legacyMediaCell struct {
	legacyTextCell
	url      string
	artifact core.MediaArtifact
}

func (legacyMediaCell) Names() []string { return []string{"show_media"} }
func (c legacyMediaCell) Call(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return json.Marshal(map[string]string{"text": c.url})
}
func (c legacyMediaCell) EmittedMedia(parts []core.ToolContentPart) []core.MediaArtifact {
	for _, part := range parts {
		if part.Type == core.ToolContentPartText && part.Text == c.url {
			return []core.MediaArtifact{c.artifact}
		}
	}
	return nil
}

func TestLegacyMediaOnlyFromExplicitOutput(t *testing.T) {
	artifact := core.MediaArtifact{Reference: strings.Repeat("a", 32), StoredPath: "/private/media.png", MediaType: "image/png"}
	cell := legacyMediaCell{url: core.CodeModeMediaURLPrefix + artifact.Reference, artifact: artifact}
	for _, code := range []string{`return r.text`, `throw Error(r.text)`} {
		ctx := core.ContextWithCodeModeCell(context.Background(), cell)
		args, _ := json.Marshal(map[string]string{"code": `const r = await tools.show_media({}); ` + code})
		output, err := New().Execute(ctx, args)
		if err != nil || !strings.Contains(output.Content, cell.url) || strings.Contains(output.Content, artifact.Path()) {
			t.Fatalf("unexpected result for %q: %+v, %v", code, output, err)
		}
		if strings.HasPrefix(code, "return") {
			if len(output.Media) != 1 || output.Media[0] != artifact {
				t.Fatalf("missing legacy attachment: %+v", output)
			}
		} else if len(output.Media) != 0 {
			t.Fatalf("error receipt granted media: %+v", output)
		}
	}
}
