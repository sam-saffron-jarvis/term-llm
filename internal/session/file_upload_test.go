package session

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

// testPNG encodes a real image, which upload storage checks before stripping bytes.
func testPNG(t *testing.T) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := png.Encode(&out, image.NewNRGBA(image.Rect(0, 0, 3, 4))); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestMessagePreservesFileDataForStorageReplay(t *testing.T) {
	const b64 = "YSxiCg=="
	msg := NewMessage("sess_test", core.Message{Role: core.RoleUser, Parts: []core.Part{{
		Type: core.PartFile,
		Text: llm.FormatEmbeddedFileText("data.csv", "text/csv", "a,b\n"),
		FileData: &core.ToolFileData{
			MediaType: "text/csv",
			Base64:    b64,
			Filename:  "data.csv",
			SizeBytes: 4,
		},
	}}}, 0)

	if msg.Parts[0].FileData == nil {
		t.Fatal("FileData was removed; want upload data preserved for session replay")
	}
	if msg.Parts[0].FileData.Base64 != b64 {
		t.Fatalf("stored base64 = %q, want %q", msg.Parts[0].FileData.Base64, b64)
	}
	if !strings.Contains(msg.TextContent, "a,b") {
		t.Fatalf("TextContent = %q, want file text fallback", msg.TextContent)
	}

	partsJSON, err := msg.PartsJSON()
	if err != nil {
		t.Fatalf("PartsJSON: %v", err)
	}
	if !strings.Contains(partsJSON, b64) {
		t.Fatalf("parts json did not preserve base64 data: %s", partsJSON)
	}

	var roundTrip Message
	if err := roundTrip.SetPartsFromJSON(partsJSON); err != nil {
		t.Fatalf("SetPartsFromJSON: %v", err)
	}
	encoded, _ := json.Marshal(roundTrip.Parts)
	if !strings.Contains(string(encoded), b64) {
		t.Fatalf("round-trip parts did not preserve base64: %s", encoded)
	}
}

func TestMessagePreservesImageBase64ByDefault(t *testing.T) {
	const b64 = "aW1hZ2UtYnl0ZXM="
	msg := NewMessage("sess_test", core.Message{Role: core.RoleUser, Parts: []core.Part{{
		Type:      core.PartImage,
		ImagePath: "/tmp/upload.png",
		ImageData: &core.ToolImageData{MediaType: "image/png", Base64: b64, Detail: "high", Width: 1200, Height: 800},
	}}}, 0)

	partsJSON, err := msg.PartsJSON()
	if err != nil {
		t.Fatalf("PartsJSON: %v", err)
	}
	if !strings.Contains(partsJSON, b64) {
		t.Fatalf("parts json did not preserve image base64 by default: %s", partsJSON)
	}
}

func TestMessageStripsImageBase64WhenStorageOptionEnabled(t *testing.T) {
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	uploadPath := filepath.Join(dataHome, "term-llm", "uploads", "upload.png")
	if err := os.MkdirAll(filepath.Dir(uploadPath), 0o700); err != nil {
		t.Fatalf("mkdir uploads: %v", err)
	}
	if err := os.WriteFile(uploadPath, []byte("image-bytes"), 0o600); err != nil {
		t.Fatalf("write upload: %v", err)
	}
	const b64 = "aW1hZ2UtYnl0ZXM="
	msg := NewMessage("sess_test", core.Message{Role: core.RoleUser, Parts: []core.Part{{
		Type:      core.PartImage,
		ImagePath: uploadPath,
		ImageData: &core.ToolImageData{MediaType: "image/png", Base64: b64, Detail: "high", Width: 1200, Height: 800},
	}}}, 0)

	if msg.Parts[0].ImageData == nil || msg.Parts[0].ImageData.Base64 != b64 {
		t.Fatal("in-memory message should preserve image base64 for the active request")
	}
	partsJSON, err := msg.PartsJSONForStorage(true)
	if err != nil {
		t.Fatalf("PartsJSONForStorage: %v", err)
	}
	if strings.Contains(partsJSON, b64) {
		t.Fatalf("storage parts json retained image base64 despite strip option: %s", partsJSON)
	}

	var roundTrip Message
	if err := roundTrip.SetPartsFromJSON(partsJSON); err != nil {
		t.Fatalf("SetPartsFromJSON: %v", err)
	}
	part := roundTrip.Parts[0]
	if part.ImagePath != uploadPath {
		t.Fatalf("ImagePath = %q, want preserved path", part.ImagePath)
	}
	if part.ImageData == nil {
		t.Fatal("ImageData is nil, want media metadata preserved")
	}
	if part.ImageData.Base64 != "" {
		t.Fatalf("ImageData.Base64 = %q, want stripped", part.ImageData.Base64)
	}
	if part.ImageData.MediaType != "image/png" || part.ImageData.Detail != "high" || part.ImageData.Width != 1200 || part.ImageData.Height != 800 {
		t.Fatalf("ImageData metadata = %+v, want media type/detail/dimensions preserved", part.ImageData)
	}
}

func TestSQLiteStoreStripImageBase64Config(t *testing.T) {
	ctx := context.Background()
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	uploadPath := filepath.Join(dataHome, "term-llm", "uploads", "upload.png")
	if err := os.MkdirAll(filepath.Dir(uploadPath), 0o700); err != nil {
		t.Fatalf("mkdir uploads: %v", err)
	}
	png := testPNG(t)
	if err := os.WriteFile(uploadPath, png, 0o600); err != nil {
		t.Fatalf("write upload: %v", err)
	}
	store, err := NewSQLiteStore(Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db"), StripImageBase64: true})
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	defer store.Close()

	sess := &Session{ID: "sess_strip", Provider: "mock", Model: "mock"}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatalf("Create: %v", err)
	}
	b64 := base64.StdEncoding.EncodeToString(png)
	msg := NewMessage(sess.ID, core.Message{Role: core.RoleUser, Parts: []core.Part{{
		Type:      core.PartImage,
		ImagePath: uploadPath,
		ImageData: &core.ToolImageData{MediaType: "image/png", Base64: b64},
	}}}, -1)
	if err := store.AddMessage(ctx, sess.ID, msg); err != nil {
		t.Fatalf("AddMessage: %v", err)
	}

	got, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(got) != 1 || len(got[0].Parts) != 1 {
		t.Fatalf("expected one user image, got %+v", got)
	}
	part := got[0].Parts[0]
	if part.ImagePath != uploadPath {
		t.Fatalf("ImagePath = %q, want preserved", part.ImagePath)
	}
	if part.ImageData == nil || part.ImageData.MediaType != "image/png" {
		t.Fatalf("ImageData = %+v, want media metadata preserved", part.ImageData)
	}
	if part.ImageData.Base64 != "" {
		t.Fatalf("Base64 = %q, want stripped by store config", part.ImageData.Base64)
	}
}

func TestSQLiteStoreToolImageBase64Config(t *testing.T) {
	png := testPNG(t)
	image := core.ToolImageData{MediaType: "image/png", Base64: base64.StdEncoding.EncodeToString(png), Width: 3, Height: 4, Detail: "high"}
	for _, tc := range []struct {
		name  string
		strip bool
	}{
		{"default", false},
		{"strip", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			home := t.TempDir()
			t.Setenv("XDG_DATA_HOME", home)
			store, err := NewSQLiteStore(Config{Enabled: true, Path: filepath.Join(home, "sessions.db"), StripImageBase64: tc.strip})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			sess := &Session{ID: "sess_tool", Provider: "mock", Model: "mock"}
			if err := store.Create(ctx, sess); err != nil {
				t.Fatal(err)
			}
			inline := image
			tool := NewMessage(sess.ID, core.ToolResultMessageFromOutput("call", "view_image", core.ToolOutput{
				ContentParts: []core.ToolContentPart{{Type: core.ToolContentPartImageData, ImageData: &inline}},
			}, nil), -1)
			if err := store.AddMessage(ctx, sess.ID, tool); err != nil {
				t.Fatal(err)
			}
			if len(tool.Parts) != 1 || tool.Parts[0].ToolResult == nil || len(tool.Parts[0].ToolResult.ContentParts) != 1 {
				t.Fatal("missing active tool image after save")
			}
			active := tool.Parts[0].ToolResult.ContentParts[0]
			if active.ImagePath != "" || active.ImageData == nil || *active.ImageData != image {
				t.Fatalf("saving mutated the active request: %+v", active)
			}
			var raw string
			if err := store.db.QueryRowContext(ctx, "SELECT parts FROM messages WHERE id = ?", tool.ID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(raw, image.Base64) == tc.strip {
				t.Fatalf("unexpected inline data in stored parts: %s", raw)
			}
			got, err := store.GetMessages(ctx, sess.ID, 0, 0)
			if err != nil || len(got) != 1 || len(got[0].Parts) != 1 {
				t.Fatalf("reloaded messages: %+v, %v", got, err)
			}
			result := got[0].Parts[0].ToolResult
			if result == nil || len(result.ContentParts) != 1 || !core.ToolResultHasDisplayMedia(result) {
				t.Fatalf("expected a displayable tool image, got %+v", result)
			}
			item := result.ContentParts[0]
			want := image
			if tc.strip {
				want.Base64 = ""
				if data, ok := uploadstore.ReadUploadImage(item.ImagePath); !ok || !bytes.Equal(data, png) {
					t.Fatalf("saved image at %q does not match the original", item.ImagePath)
				}
			} else if item.ImagePath != "" {
				t.Fatalf("unexpected path in default mode: %q", item.ImagePath)
			}
			if item.ImageData == nil || *item.ImageData != want {
				t.Fatalf("reloaded image = %+v, want %+v", item.ImageData, want)
			}
		})
	}
}

func TestMessageDoesNotStripImageBase64ForNonUploadPath(t *testing.T) {
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	outsidePath := filepath.Join(t.TempDir(), "upload.png")
	if err := os.WriteFile(outsidePath, []byte("image-bytes"), 0o600); err != nil {
		t.Fatalf("write outside path: %v", err)
	}
	const b64 = "aW1hZ2UtYnl0ZXM="
	msg := NewMessage("sess_test", core.Message{Role: core.RoleUser, Parts: []core.Part{{
		Type:      core.PartImage,
		ImagePath: outsidePath,
		ImageData: &core.ToolImageData{MediaType: "image/png", Base64: b64},
	}}}, 0)

	partsJSON, err := msg.PartsJSONForStorage(true)
	if err != nil {
		t.Fatalf("PartsJSONForStorage: %v", err)
	}
	if !strings.Contains(partsJSON, b64) {
		t.Fatalf("storage parts json stripped non-upload image base64: %s", partsJSON)
	}
}
