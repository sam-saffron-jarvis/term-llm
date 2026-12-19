package serve

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

func newServeServerForMediaTest(t *testing.T) *serveServer {
	t.Helper()
	dir := t.TempDir()
	srv := &serveServer{cfgRef: &config.Config{}}
	srv.cfgRef.Image.OutputDir = dir
	return srv
}

// pngBytes is a minimal but valid 1×1 PNG.
var pngBytes = func() []byte {
	// 1×1 red PNG (67 bytes)
	const encoded = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8/5+hHgAHggJ/PchI6QAAAABJRU5ErkJggg=="
	b, _ := base64.StdEncoding.DecodeString(encoded)
	return b
}()

// TestToolContentPartsPayloadEmpty returns nil for empty input.
func TestToolContentPartsPayloadEmpty(t *testing.T) {
	srv := newServeServerForMediaTest(t)
	if got := srv.toolContentPartsPayload(nil); got != nil {
		t.Errorf("expected nil for empty parts, got %v", got)
	}
	if got := srv.toolContentPartsPayload([]core.ToolContentPart{}); got != nil {
		t.Errorf("expected nil for zero-len parts, got %v", got)
	}
}

// TestToolContentPartsPayloadTextOnly returns a text entry.
func TestToolContentPartsPayloadTextOnly(t *testing.T) {
	srv := newServeServerForMediaTest(t)
	parts := []core.ToolContentPart{
		{Type: core.ToolContentPartText, Text: "hello world"},
	}
	got := srv.toolContentPartsPayload(parts)
	if len(got) != 1 {
		t.Fatalf("expected 1 part, got %d", len(got))
	}
	if got[0]["type"] != "text" {
		t.Errorf("type = %v, want text", got[0]["type"])
	}
	if got[0]["text"] != "hello world" {
		t.Errorf("text = %v, want hello world", got[0]["text"])
	}
}

// TestToolContentPartsPayloadEmptyTextDropped drops empty text parts.
func TestToolContentPartsPayloadEmptyTextDropped(t *testing.T) {
	srv := newServeServerForMediaTest(t)
	parts := []core.ToolContentPart{
		{Type: core.ToolContentPartText, Text: ""},
	}
	if got := srv.toolContentPartsPayload(parts); got != nil {
		t.Errorf("expected nil when only empty text parts, got %v", got)
	}
}

// TestToolContentPartsPayloadImageMaterialized materializes a valid inline PNG
// and verifies the URL is a route URL (not a bare filesystem path).
func TestToolContentPartsPayloadImageMaterialized(t *testing.T) {
	srv := newServeServerForMediaTest(t)
	b64 := base64.StdEncoding.EncodeToString(pngBytes)
	parts := []core.ToolContentPart{
		{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{
			MediaType: "image/png",
			Base64:    b64,
		}},
	}
	got := srv.toolContentPartsPayload(parts)
	if len(got) != 1 {
		t.Fatalf("expected 1 part, got %d", len(got))
	}
	if got[0]["type"] != "image" {
		t.Errorf("type = %v, want image", got[0]["type"])
	}
	url, ok := got[0]["url"].(string)
	if !ok || url == "" {
		t.Fatalf("url missing or empty: %v", got[0]["url"])
	}
	// Must be a route URL (/images/...) not a filesystem path (/tmp/...).
	if !strings.HasPrefix(url, "/") {
		t.Errorf("url must start with /: got %q", url)
	}
	wantPrefix := srv.cfg.imagesRoute()
	if !strings.HasPrefix(url, wantPrefix) {
		t.Errorf("url %q must start with images route %q (not a raw filesystem path)", url, wantPrefix)
	}
	if got[0]["media_type"] != "image/png" {
		t.Errorf("media_type = %v, want image/png", got[0]["media_type"])
	}
}

// TestToolContentPartsPayloadImageWithDimensions carries width/height.
func TestToolContentPartsPayloadImageWithDimensions(t *testing.T) {
	srv := newServeServerForMediaTest(t)
	b64 := base64.StdEncoding.EncodeToString(pngBytes)
	parts := []core.ToolContentPart{
		{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{
			MediaType: "image/png",
			Base64:    b64,
			Width:     100,
			Height:    200,
		}},
	}
	got := srv.toolContentPartsPayload(parts)
	if len(got) != 1 {
		t.Fatalf("expected 1 part, got %d", len(got))
	}
	if got[0]["width"] != 100 {
		t.Errorf("width = %v, want 100", got[0]["width"])
	}
	if got[0]["height"] != 200 {
		t.Errorf("height = %v, want 200", got[0]["height"])
	}
}

// TestToolContentPartsPayloadOversizedImageDropped drops images that exceed the limit.
func TestToolContentPartsPayloadOversizedImageDropped(t *testing.T) {
	srv := newServeServerForMediaTest(t)
	tooLarge := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", maxMaterializedSessionImageBytes+1)))
	parts := []core.ToolContentPart{
		{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{
			MediaType: "image/png",
			Base64:    tooLarge,
		}},
	}
	if got := srv.toolContentPartsPayload(parts); got != nil {
		t.Errorf("expected nil for oversized image, got %v", got)
	}
}

// TestToolContentPartsPayloadNilImageDataDropped drops image parts with nil ImageData.
func TestToolContentPartsPayloadNilImageDataDropped(t *testing.T) {
	srv := newServeServerForMediaTest(t)
	parts := []core.ToolContentPart{
		{Type: core.ToolContentPartImageData, ImageData: nil},
	}
	if got := srv.toolContentPartsPayload(parts); got != nil {
		t.Errorf("expected nil for nil ImageData, got %v", got)
	}
}

// TestToolContentPartsPayloadOrderPreserved preserves text/image/text ordering.
func TestToolContentPartsPayloadOrderPreserved(t *testing.T) {
	srv := newServeServerForMediaTest(t)
	b64 := base64.StdEncoding.EncodeToString(pngBytes)
	parts := []core.ToolContentPart{
		{Type: core.ToolContentPartText, Text: "before"},
		{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{MediaType: "image/png", Base64: b64}},
		{Type: core.ToolContentPartText, Text: "after"},
	}
	got := srv.toolContentPartsPayload(parts)
	if len(got) != 3 {
		t.Fatalf("expected 3 parts, got %d", len(got))
	}
	if got[0]["type"] != "text" {
		t.Errorf("[0] type = %v, want text", got[0]["type"])
	}
	if got[1]["type"] != "image" {
		t.Errorf("[1] type = %v, want image", got[1]["type"])
	}
	if got[2]["type"] != "text" {
		t.Errorf("[2] type = %v, want text", got[2]["type"])
	}
	if got[0]["text"] != "before" {
		t.Errorf("[0] text = %v, want before", got[0]["text"])
	}
	if got[2]["text"] != "after" {
		t.Errorf("[2] text = %v, want after", got[2]["text"])
	}
}

func requirePublicToolImageJSON(t *testing.T, srv *serveServer, payload any) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	// Normalize JSON-escaped Windows separators as well as native paths.
	body := strings.ReplaceAll(string(data), `\\`, "/")
	for _, forbidden := range []string{`"image_path"`, `"base64"`, filepath.ToSlash(serveUploadsDir()), filepath.ToSlash(srv.imageOutputDir())} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("tool payload exposed %q: %s", forbidden, body)
		}
	}
}

func requireToolImageURL(t *testing.T, srv *serveServer, route string, want []byte) {
	t.Helper()
	u, err := url.Parse(route)
	if err != nil || !strings.HasPrefix(route, srv.cfg.imagesRoute()) {
		t.Fatalf("expected an image route, got %q", route)
	}
	w := httptest.NewRecorder()
	srv.handleImage(w, httptest.NewRequest(http.MethodGet, u.RequestURI(), nil))
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), want) {
		t.Fatalf("GET %s: served %d, %d bytes; want original image", route, w.Code, w.Body.Len())
	}
}

func TestToolContentPartsPayloadStoredImage(t *testing.T) {
	srv := newServeServerForMediaTest(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	path := filepath.Join(serveUploadsDir(), "private#frame.png")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	item := core.ToolContentPart{Type: core.ToolContentPartImageData, ImagePath: path}
	got := srv.toolContentPartsPayload([]core.ToolContentPart{item})
	if len(got) != 1 || got[0]["type"] != "image" || len(got[0]) != 2 {
		t.Fatalf("path-only payload: %v", got)
	}
	requirePublicToolImageJSON(t, srv, got)
	route, _ := got[0]["url"].(string)
	requireToolImageURL(t, srv, route, pngBytes)

	item.ImageData = &core.ToolImageData{MediaType: "image/png", Width: 1, Height: 1}
	parts := []core.ToolContentPart{
		{Type: core.ToolContentPartText, Text: "before"},
		item,
		{Type: core.ToolContentPartText, Text: "after"},
	}
	got = srv.toolContentPartsPayload(parts)
	if len(got) != 3 || got[0]["text"] != "before" || got[2]["text"] != "after" ||
		got[1]["media_type"] != "image/png" || got[1]["width"] != 1 || got[1]["height"] != 1 {
		t.Fatalf("ordered image payload: %v", got)
	}
	requirePublicToolImageJSON(t, srv, got)
	route, _ = got[1]["url"].(string)
	requireToolImageURL(t, srv, route, pngBytes)

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := srv.toolContentPartsPayload(parts); len(got) != 2 || got[0]["text"] != "before" || got[1]["text"] != "after" {
		t.Fatalf("missing upload should drop only the image: %v", got)
	}
}

func TestToolContentPartsPayloadInlineWithExternalPath(t *testing.T) {
	srv := newServeServerForMediaTest(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	// The external path would be serveable as a legacy image, but the bytes
	// for this ordered part must come from the valid inline image instead.
	outside := filepath.Join(srv.imageOutputDir(), "outside.png")
	if err := os.WriteFile(outside, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	inline := makeOrientation6JPEG(t, 8, 4)
	got := srv.toolContentPartsPayload([]core.ToolContentPart{{
		Type: core.ToolContentPartImageData, ImagePath: outside,
		ImageData: &core.ToolImageData{MediaType: "image/jpeg", Base64: base64.StdEncoding.EncodeToString(inline)},
	}})
	if len(got) != 1 || got[0]["media_type"] != "image/jpeg" {
		t.Fatalf("inline payload: %v", got)
	}
	requirePublicToolImageJSON(t, srv, got)
	route, _ := got[0]["url"].(string)
	requireToolImageURL(t, srv, route, inline)
}

func TestToolContentPartsPayloadRejectsUnsafeStoredImages(t *testing.T) {
	srv := newServeServerForMediaTest(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	dir := serveUploadsDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// These directories are allowed for legacy tool images, not stored parts.
	srv.cfg.writeDirs = []string{t.TempDir()}
	outside := filepath.Join(srv.imageOutputDir(), "outside.png")
	granted := filepath.Join(srv.cfg.writeDirs[0], "granted.png")
	large := filepath.Join(dir, "large.png")
	for _, file := range []string{outside, granted, large} {
		if err := os.WriteFile(file, pngBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Truncate(large, maxMaterializedSessionImageBytes+1); err != nil {
		t.Fatal(err)
	}
	bad := []string{"", dir, outside, granted, large, filepath.Join(dir, "missing.png")}
	link := filepath.Join(dir, "link.png")
	if os.Symlink(outside, link) == nil {
		bad = append(bad, link)
	}
	for _, path := range bad {
		item := core.ToolContentPart{
			Type: core.ToolContentPartImageData, ImagePath: path,
			ImageData: &core.ToolImageData{MediaType: "image/png", Width: 1, Height: 1},
		}
		if got := srv.toolContentPartsPayload([]core.ToolContentPart{item}); got != nil {
			t.Errorf("published %q: %v", path, got)
		}
	}
}

func TestCodeModeImageAliasesReloadAndStream(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	srv, store, sess := newTranscriptHandlerServerWithConfig(t, session.Config{StripImageBase64: true})
	srv.cfgRef = &config.Config{Image: config.ImageConfig{OutputDir: t.TempDir()}}
	data := &core.ToolImageData{MediaType: "image/png", Base64: base64.StdEncoding.EncodeToString(pngBytes)}
	alias, ok := uploadstore.SaveImageDataToUploads(data)
	if !ok {
		t.Fatal("save upload")
	}
	out := core.ToolOutput{Images: []string{alias}, ContentParts: []core.ToolContentPart{{Type: core.ToolContentPartImageData, ImageData: data}}}
	msg := core.ToolResultMessageFromOutput("call", "spawn_script", out, nil)
	if err := store.AddMessage(t.Context(), sess.ID, session.NewMessage(sess.ID, msg, -1)); err != nil {
		t.Fatal(err)
	}
	project := func() (sessionMessagePartEntry, sessionMessagePartEntry) {
		t.Helper()
		messages, err := store.GetMessages(t.Context(), sess.ID, 0, 0)
		if err != nil || len(messages) != 1 {
			t.Fatalf("reload: %v, %v", messages, err)
		}
		result := messages[0].Parts[0].ToolResult
		if result == nil || len(result.ContentParts) != 1 || result.ContentParts[0].ImagePath != alias || len(result.Images) != 1 || result.Images[0] != alias {
			t.Fatalf("missing stored alias: %+v", result)
		}
		reload := srv.sessionMessageEntries(messages)[0].Parts[0]
		run := newResponseRun("resp", sess.ID, "", "mock", 1, func() {})
		ev := core.Event{Type: core.EventToolExecEnd, ToolName: result.Name, ToolCallID: result.ID, ToolSuccess: true, ToolImages: result.Images, ToolContentParts: result.ContentParts}
		if err := srv.appendResponseRunEvent(&serveRuntime{}, run, &responseRunStreamState{}, ev); err != nil {
			t.Fatal(err)
		}
		var stream sessionMessagePartEntry
		if err := json.Unmarshal(run.events[0].Data, &stream); err != nil {
			t.Fatal(err)
		}
		return reload, stream
	}
	reload, stream := project()
	if len(reload.Images) != 1 {
		t.Fatalf("missing valid display alias: %v", reload.Images)
	}
	requireToolImageURL(t, srv, reload.Images[0], pngBytes)
	for _, part := range []sessionMessagePartEntry{reload, stream} {
		requirePublicToolImageJSON(t, srv, part)
		if len(part.ContentParts) != 1 {
			t.Fatalf("missing ordered image: %v", part.ContentParts)
		}
		route, _ := part.ContentParts[0]["url"].(string)
		requireToolImageURL(t, srv, route, pngBytes)
	}
	// The generic resolvers would accept this target, including via /files/.
	outside := filepath.Join(srv.imageOutputDir(), "outside.png")
	if err := os.WriteFile(outside, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	for _, dir := range []string{"", t.TempDir()} {
		srv.cfg.filesDir = dir
		reload, stream := project()
		for _, part := range []sessionMessagePartEntry{reload, stream} {
			if len(part.Images) != 0 || len(part.ContentParts) != 0 {
				t.Errorf("republished rejected upload (filesDir=%q): %+v", dir, part)
			}
		}
	}
}
