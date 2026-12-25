package serve

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/share"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func newServeShareImageFixture(t *testing.T) (*serveServer, int64) {
	t.Helper()
	store := sessiontest.New(t)
	img := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	img.SetNRGBA(1, 1, color.NRGBA{R: 200, A: 255})
	var encoded bytes.Buffer
	must.NoErr(t, png.Encode(&encoded, img))
	generated := filepath.Join(t.TempDir(), "generated.png")
	must.NoErr(t, os.WriteFile(generated, encoded.Bytes(), 0o600))
	now := time.Now().UTC()
	sess := &session.Session{ID: "share-session", Name: "Images", Provider: "mock", Model: "model", Mode: session.ModeChat, Origin: session.OriginWeb, CreatedAt: now, UpdatedAt: now}
	must.NoErr(t, store.Create(context.Background(), sess))
	call := core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "c1", Name: "image_generate", Arguments: []byte(`{}`)}}}}
	result := core.Message{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: "c1", Name: "image_generate", Content: "Generated image successfully.", Images: []string{generated}}}}}
	for _, message := range []core.Message{core.UserText("draw a dot"), call, result, core.AssistantText("Here is your dot.")} {
		must.NoErr(t, store.AddMessage(context.Background(), sess.ID, session.NewMessage(sess.ID, message, -1)))
	}
	messages, err := store.GetMessages(context.Background(), sess.ID, 0, 0)
	must.NoErr(t, err)
	return &serveServer{store: store}, messages[len(messages)-1].ID
}

func assetProviderMock() *serveSharePublisherMock {
	return &serveSharePublisherMock{
		caps: share.Capabilities{
			Protocol: share.Protocol, Version: share.Version,
			Provider:   share.Provider{ID: "acme", Name: "Acme"},
			Operations: []share.Operation{share.OperationCreate}, Visibilities: []share.Visibility{share.VisibilityUnlisted},
			DefaultVisibility: share.VisibilityUnlisted, AssetMediaTypes: []string{"image/png", "image/jpeg"},
		},
		result: share.Result{Provider: "acme", ID: "x", URL: "https://share.example/x", Visibility: share.VisibilityUnlisted, Ready: true},
	}
}

func TestCreateSessionShareSendsImageAssetsForResponse(t *testing.T) {
	server, anchor := newServeShareImageFixture(t)
	mock := assetProviderMock()
	server.sharing.PublisherFactory = func() (share.Publisher, error) { return mock, nil }
	rr := serveShareRequest(t, server, `{"anchor_message_id":`+formatInt64(anchor)+`,"scope":"response"}`)
	webtest.Status(t, rr, 201)
	var asset string
	for name := range mock.files {
		if strings.HasPrefix(name, "assets/") && strings.HasSuffix(name, ".png") {
			asset = name
		}
	}
	if asset == "" {
		t.Fatalf("no image asset in bundle: %v", mapKeys(mock.files))
	}
	if !strings.Contains(mock.files["index.html"], `src="`+asset+`"`) || !strings.Contains(mock.files["session.md"], "("+asset+")") {
		t.Fatal("transcript does not reference the image asset")
	}
	if strings.Contains(mock.files["index.html"], "draw a dot") || strings.Contains(mock.files["index.html"], "image_generate") {
		t.Fatal("response share leaked the prompt or tool activity")
	}
}

func TestCreateSessionShareCanExcludeImages(t *testing.T) {
	server, anchor := newServeShareImageFixture(t)
	mock := assetProviderMock()
	server.sharing.PublisherFactory = func() (share.Publisher, error) { return mock, nil }
	rr := serveShareRequest(t, server, `{"anchor_message_id":`+formatInt64(anchor)+`,"scope":"conversation","include_images":false}`)
	webtest.Status(t, rr, 201)
	if len(mock.files) != 2 || strings.Contains(mock.files["index.html"], "<img") {
		t.Fatalf("images were included: %v", mapKeys(mock.files))
	}
}

func mapKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

func TestCreateSessionShareConversationWithoutTools(t *testing.T) {
	server, anchor := newServeShareImageFixture(t)
	mock := assetProviderMock()
	server.sharing.PublisherFactory = func() (share.Publisher, error) { return mock, nil }
	rr := serveShareRequest(t, server, `{"anchor_message_id":`+formatInt64(anchor)+`,"scope":"conversation","include_tools":false}`)
	webtest.Status(t, rr, 201)
	html := mock.files["index.html"]
	if strings.Contains(html, "image_generate") || strings.Contains(html, "Generated image successfully") {
		t.Fatal("tool activity was included")
	}
	if !strings.Contains(html, "draw a dot") || !strings.Contains(html, "Here is your dot.") {
		t.Fatal("conversation text was dropped")
	}
	assets := 0
	for name := range mock.files {
		if strings.HasPrefix(name, "assets/") {
			assets++
		}
	}
	if assets != 1 {
		t.Fatalf("generated image assets = %d, want 1", assets)
	}
}
