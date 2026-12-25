package serve

import (
	"context"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/mediafixture"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"os"
	"path/filepath"
	"testing"
)

func addShareAudioFixture(t *testing.T, store session.Store, id string) int64 {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private-recording.mp3")
	must.NoErr(t, os.WriteFile(path, mediafixture.MP3(), 0o600))
	item := core.MediaArtifact{Reference: "0123456789abcdef0123456789abcdef", SourcePath: path, Name: "narration.mp3", MediaType: "audio/mpeg"}
	messages := []core.Message{
		{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{Name: "show_media", Media: []core.MediaArtifact{item}}}}},
		core.AssistantText("![Listen](term-llm-media://" + item.Reference + ")"),
	}
	for _, message := range messages {
		must.NoErr(t, store.AddMessage(context.Background(), id, session.NewMessage(id, message, -1)))
	}
	rows, err := store.GetMessages(context.Background(), id, 0, 0)
	must.NoErr(t, err)
	return rows[len(rows)-1].ID
}
