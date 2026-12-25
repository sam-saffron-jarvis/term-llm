package ask

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	appserve "github.com/term-llm/term-llm/internal/app/serve"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestDeriveAskResumeAutoToolsFromMissingStructuredAttachment(t *testing.T) {
	store := sessiontest.New(t)
	ctx := context.Background()
	sess := &session.Session{ID: session.NewID(), Provider: "mock", Model: "mock", Mode: session.ModeAsk}
	must.NoErr(t, store.Create(ctx, sess))
	message := core.Message{Role: core.RoleUser, Parts: []core.Part{{
		Type: core.PartImage, ImagePath: filepath.Join(t.TempDir(), "missing.png"), ImageData: &core.ToolImageData{MediaType: "image/png"},
	}}}
	must.NoErr(t, store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, message, -1)))
	settings := appserve.SessionSettings{Tools: tools.ShellToolName}
	deriveAskResumeAutoTools(ctx, store, sess, &settings)
	if settings.Tools != tools.ShellToolName {
		t.Fatalf("configured Tools changed to %q", settings.Tools)
	}
	if strings.Join(settings.AutoTools, ",") != tools.ReadFileToolName+","+tools.ViewImageToolName {
		t.Fatalf("AutoTools = %v", settings.AutoTools)
	}
}
