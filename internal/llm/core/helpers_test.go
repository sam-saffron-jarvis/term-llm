package core

import (
	"strings"
	"testing"
)

func TestChooseModelAndTruncate(t *testing.T) {
	if got := ChooseModel("  ", "fb"); got != "fb" {
		t.Fatalf("ChooseModel blank = %q", got)
	}
	if got := ChooseModel("m", "fb"); got != "m" {
		t.Fatalf("ChooseModel = %q", got)
	}
	if got := Truncate("abcdef", 3); got != "abc..." {
		t.Fatalf("Truncate = %q", got)
	}
	if got := Truncate("abc", 3); got != "abc" {
		t.Fatalf("Truncate short = %q", got)
	}
}

func TestFlattenSystemUser(t *testing.T) {
	msgs := []Message{
		{Role: RoleSystem, Parts: []Part{{Type: PartText, Text: "sys"}}},
		{Role: RoleUser, Parts: []Part{{Type: PartText, Text: "a"}, {Type: PartFile, Text: "b"}}},
		{Role: RoleTool, Parts: []Part{{Type: PartToolResult, ToolResult: &ToolResult{Content: "res"}}}},
	}
	sys, user := FlattenSystemUser(msgs)
	if sys != "sys" || user != "ab\n\nres" {
		t.Fatalf("got %q %q", sys, user)
	}
}

func TestTruncateToolResultContentKeepsImages(t *testing.T) {
	parts := []ToolContentPart{
		{Type: ToolContentPartText, Text: strings.Repeat("a", 50)},
		{Type: ToolContentPartImageData, ImageData: &ToolImageData{MediaType: "image/png", Base64: "AAAA"}},
		{Type: ToolContentPartImageData, ImagePath: "frame.png"},
		{Type: ToolContentPartText, Text: strings.Repeat("b", 50)},
	}
	content, out := TruncateToolResultContent("", parts, 20)
	if len(out) != 4 || out[1].Type != ToolContentPartImageData || out[2] != parts[2] {
		t.Fatalf("parts not preserved: %+v", out)
	}
	if !strings.Contains(content, "chars truncated") || parts[0].Text != strings.Repeat("a", 50) {
		t.Fatalf("unexpected content %q / input mutated", content)
	}
	if _, _, ok := ToolResultImageData(out[1]); !ok {
		t.Fatal("expected valid image data")
	}
}

func TestSanitizeToolHistory(t *testing.T) {
	call := func(id string) Part {
		return Part{Type: PartToolCall, ToolCall: &ToolCall{ID: id, Name: "n"}}
	}
	msgs := []Message{
		{Role: RoleEvent},
		{Role: RoleAssistant, Parts: []Part{call("1"), call("2")}},
		{Role: RoleTool, Parts: []Part{{Type: PartToolResult, ToolResult: &ToolResult{ID: "1"}}, {Type: PartToolResult, ToolResult: &ToolResult{ID: "x"}}}},
	}
	out := SanitizeToolHistory(msgs)
	if len(out) != 2 {
		t.Fatalf("len = %d", len(out))
	}
	if out[0].Parts[1].Type != PartText || !strings.Contains(out[0].Parts[1].Text, "interrupted") {
		t.Fatalf("orphan call not converted: %+v", out[0].Parts)
	}
	if len(out[1].Parts) != 1 {
		t.Fatalf("orphan result kept: %+v", out[1].Parts)
	}
}

func TestStoredToolImageDisplayMedia(t *testing.T) {
	for _, tc := range []struct {
		name, path     string
		data           *ToolImageData
		display, ready bool
	}{
		{"path only", "frame.png", nil, true, false},
		{"missing MIME", "frame.png", &ToolImageData{}, true, false},
		{"supported MIME", "frame.png", &ToolImageData{MediaType: " image/png "}, true, false},
		{"unsupported MIME", "frame.png", &ToolImageData{MediaType: "text/html"}, false, false},
		{"no source", "", nil, false, false},
		{"blank sources", " \t", &ToolImageData{MediaType: "image/png", Base64: " \n"}, false, false},
		{"untyped inline", "", &ToolImageData{Base64: "AAAA"}, false, false},
		{"unsupported inline", "", &ToolImageData{MediaType: "text/html", Base64: "AAAA"}, false, false},
		{"supported inline", "", &ToolImageData{MediaType: "image/png", Base64: "AAAA"}, true, true},
		{"index skips decoding", "", &ToolImageData{MediaType: "image/png", Base64: "invalid!"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := &ToolResult{ContentParts: []ToolContentPart{{Type: ToolContentPartImageData, ImagePath: tc.path, ImageData: tc.data}}}
			if got := ToolResultHasDisplayMedia(result); got != tc.display {
				t.Errorf("display media = %t, want %t", got, tc.display)
			}
			if got := ToolResultHasImageData(result); got != tc.ready {
				t.Errorf("provider-ready = %t, want %t", got, tc.ready)
			}
		})
	}
}
