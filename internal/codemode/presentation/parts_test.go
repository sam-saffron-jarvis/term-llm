package presentation_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/codemode/presentation"
	"github.com/term-llm/term-llm/internal/llm/core"
)

// stubURL is an ImageURLFunc that returns a /images/<base64> stub URL.
func stubURL(part core.ToolContentPart) (string, bool) {
	if part.ImageData == nil {
		return "", false
	}
	base64Data := part.ImageData.Base64
	if base64Data == "" {
		return "", false
	}
	return "/images/" + base64Data[:min(8, len(base64Data))], true
}

func TestContentPartsPayload_Ignored(t *testing.T) {
	image := core.ToolContentPart{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{MediaType: "image/png", Base64: "ABCDEF"}}
	for _, tc := range []struct {
		name    string
		parts   []core.ToolContentPart
		resolve presentation.ImageURLFunc
	}{
		{"nil", nil, stubURL},
		{"empty", []core.ToolContentPart{}, stubURL},
		{"empty text", []core.ToolContentPart{{Type: core.ToolContentPartText}}, stubURL},
		{"audio", []core.ToolContentPart{{Type: core.ToolContentPartAudioData}}, stubURL},
		{"unknown type", []core.ToolContentPart{{Type: "unknown", Text: "ignored"}}, stubURL},
		{"nil image data", []core.ToolContentPart{{Type: core.ToolContentPartImageData}}, stubURL},
		{"missing bytes", []core.ToolContentPart{{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{}}}, stubURL},
		{"unresolved path", []core.ToolContentPart{{Type: core.ToolContentPartImageData, ImagePath: "missing.png"}}, stubURL},
		{"URL failure", []core.ToolContentPart{image}, func(core.ToolContentPart) (string, bool) { return "/images/failed", false }},
		{"empty URL", []core.ToolContentPart{image}, func(core.ToolContentPart) (string, bool) { return "", true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := presentation.ContentPartsPayload(tc.parts, tc.resolve); got != nil {
				t.Fatalf("expected nil for ignored parts, got %v", got)
			}
		})
	}
}

func TestContentPartsPayload_TextOnly(t *testing.T) {
	parts := []core.ToolContentPart{
		{Type: core.ToolContentPartText, Text: "hello"},
	}
	got := presentation.ContentPartsPayload(parts, stubURL)
	if len(got) != 1 {
		t.Fatalf("expected 1 part, got %d", len(got))
	}
	if got[0]["type"] != "text" || got[0]["text"] != "hello" {
		t.Errorf("unexpected part: %v", got[0])
	}
}

func TestContentPartsPayload_ImageWithURL(t *testing.T) {
	parts := []core.ToolContentPart{
		{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{
			MediaType: "image/png",
			Base64:    "ABCDEFGH",
			Width:     100,
			Height:    200,
		}},
	}
	got := presentation.ContentPartsPayload(parts, stubURL)
	if len(got) != 1 {
		t.Fatalf("expected 1 part, got %d", len(got))
	}
	p := got[0]
	if p["type"] != "image" {
		t.Errorf("expected type=image, got %v", p["type"])
	}
	url, ok := p["url"].(string)
	if !ok || url == "" {
		t.Errorf("expected non-empty url, got %v", p["url"])
	}
	if !strings.HasPrefix(url, "/images/") {
		t.Errorf("expected route URL prefix, got %q", url)
	}
	if p["media_type"] != "image/png" {
		t.Errorf("expected media_type=image/png, got %v", p["media_type"])
	}
	if p["width"] != 100 {
		t.Errorf("expected width=100, got %v", p["width"])
	}
	if p["height"] != 200 {
		t.Errorf("expected height=200, got %v", p["height"])
	}
}

func TestContentPartsPayload_Interleaved(t *testing.T) {
	parts := []core.ToolContentPart{
		{Type: core.ToolContentPartText, Text: "before"},
		{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{
			MediaType: "image/jpeg", Base64: "XYZXYZXY",
		}},
		{Type: core.ToolContentPartText, Text: "after"},
	}
	got := presentation.ContentPartsPayload(parts, stubURL)
	if len(got) != 3 {
		t.Fatalf("expected 3 parts, got %d: %v", len(got), got)
	}
	if got[0]["type"] != "text" {
		t.Errorf("part 0 should be text, got %v", got[0]["type"])
	}
	if got[1]["type"] != "image" {
		t.Errorf("part 1 should be image, got %v", got[1]["type"])
	}
	if got[2]["type"] != "text" {
		t.Errorf("part 2 should be text, got %v", got[2]["type"])
	}
}

func TestContentPartsPayload_NoDimensionsWhenZero(t *testing.T) {
	parts := []core.ToolContentPart{
		{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{
			MediaType: "image/png", Base64: "ABCDEF", Width: 0, Height: 0,
		}},
	}
	got := presentation.ContentPartsPayload(parts, stubURL)
	if len(got) != 1 {
		t.Fatalf("expected 1 part, got %d", len(got))
	}
	if _, ok := got[0]["width"]; ok {
		t.Error("width should be absent when 0")
	}
	if _, ok := got[0]["height"]; ok {
		t.Error("height should be absent when 0")
	}
}

func TestContentPartsPayload_NoMediaTypeWhenEmpty(t *testing.T) {
	parts := []core.ToolContentPart{
		{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{
			MediaType: "", Base64: "ABCDEF",
		}},
	}
	got := presentation.ContentPartsPayload(parts, stubURL)
	if len(got) != 1 {
		t.Fatalf("expected 1 part, got %d", len(got))
	}
	if _, ok := got[0]["media_type"]; ok {
		t.Error("media_type should be absent when empty")
	}
}

func TestContentPartsPayload_Stored(t *testing.T) {
	parts := []core.ToolContentPart{
		{Type: core.ToolContentPartText, Text: "before"},
		{Type: core.ToolContentPartImageData, ImagePath: "/private/frame.png", ImageData: &core.ToolImageData{
			MediaType: "image/png", Width: 12, Height: 34,
		}},
		{Type: core.ToolContentPartImageData, ImagePath: "/private/missing.png"},
		{Type: core.ToolContentPartText, Text: "between"},
		{Type: core.ToolContentPartImageData, ImagePath: "/private/path-only.png"},
		{Type: core.ToolContentPartText, Text: "after"},
	}
	got := presentation.ContentPartsPayload(parts, func(p core.ToolContentPart) (string, bool) {
		switch p.ImagePath {
		case "/private/frame.png":
			if p.ImageData == nil || p.ImageData.MediaType != "image/png" || p.ImageData.Base64 != "" {
				t.Fatalf("resolver lost stored image metadata: %+v", p)
			}
			return "/images/first.png", true
		case "/private/path-only.png":
			return "/images/second.png", true
		default:
			return "", false
		}
	})
	want := []map[string]any{
		{"type": "text", "text": "before"},
		{"type": "image", "url": "/images/first.png", "media_type": "image/png", "width": 12, "height": 34},
		{"type": "text", "text": "between"},
		{"type": "image", "url": "/images/second.png"},
		{"type": "text", "text": "after"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stored image payload = %#v, want %#v", got, want)
	}
}
