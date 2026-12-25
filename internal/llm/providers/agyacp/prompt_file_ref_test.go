package agyacp

import (
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// Reference-only uploads carry their saved-path notice in Text; an empty
// base64 block would hide the file from the model.
func TestPromptBuilderUsesReferenceTextForBytelessFile(t *testing.T) {
	var b promptBuilder
	part := core.Part{Type: core.PartFile, FilePath: "/saved/upl_x", Text: `[Audio attachment: "a.mp3" saved at "/saved/upl_x". ...]`,
		FileData: &core.ToolFileData{MediaType: "audio/mpeg", Filename: "a.mp3", UploadID: "upl_x"}}
	must.NoErr(t, b.add(part))
	if got := b.text.String(); !strings.Contains(got, `saved at "/saved/upl_x"`) || strings.Contains(got, "base64") {
		t.Fatalf("prompt text = %q", got)
	}
}
