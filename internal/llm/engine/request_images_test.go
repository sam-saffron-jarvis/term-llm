package engine_test

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

func frameHistory(parts ...core.ToolContentPart) []core.Message {
	return []core.Message{
		core.UserText("Inspect this video"),
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "call", Name: "inspect_media", Arguments: json.RawMessage(`{}`)}}}},
		core.ToolResultMessageFromOutput("call", "inspect_media", core.ToolOutput{Content: "Sampled video frames", ContentParts: parts}, nil),
	}
}

func frameRequest(t *testing.T, req core.Request, indirect bool) core.Request {
	t.Helper()
	provider := mockprovider.NewMockProvider("mock")
	if req.ToolChoice.Mode == core.ToolChoiceName {
		provider.AddToolCall("forced", req.ToolChoice.Name, map[string]any{})
	} else {
		provider.AddTextResponse("ok")
	}
	e := engine.NewEngine(provider, nil)
	e.SetIndirectVision(indirect)
	stream, err := e.Stream(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if _, err := core.CollectTextStream(stream, nil); err != nil {
		t.Fatal(err)
	}
	if len(provider.Requests) != 1 {
		t.Fatalf("requests: %d", len(provider.Requests))
	}
	return provider.Requests[0]
}

func frameResult(t *testing.T, req core.Request) *core.ToolResult {
	t.Helper()
	for _, msg := range req.Messages {
		for _, part := range msg.Parts {
			if part.ToolResult != nil && part.ToolResult.ID == "call" {
				return part.ToolResult
			}
		}
	}
	t.Fatal("provider did not receive tool result")
	return nil
}

func TestStoredToolImageConversationIdentity(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	frame := core.ToolContentPart{Type: core.ToolContentPartImageData, TimestampSeconds: 1.5, ImageData: &core.ToolImageData{MediaType: "image/jpeg", Base64: "aGVsbG8=", Detail: "high", Width: 12, Height: 34}}
	history := frameHistory(frame)
	before := frameRequest(t, core.Request{Messages: history}, false)
	msg := session.Message{Role: core.RoleTool, Parts: history[2].Parts}
	stored, err := msg.PartsJSONForStorage(true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored, "image_path") {
		t.Errorf("stored frame has no path: %s", stored)
	}
	if strings.Contains(stored, frame.ImageData.Base64) {
		t.Error("stored frame still contains base64")
	}
	reloaded := session.Message{Role: core.RoleTool}
	if err := reloaded.SetPartsFromJSON(stored); err != nil {
		t.Fatal(err)
	}
	history[2] = reloaded.ToLLMMessage()
	original := core.CloneParts(history[2].Parts)
	after := frameRequest(t, core.Request{Messages: history}, false)
	if !reflect.DeepEqual(original, history[2].Parts) {
		t.Fatal("projection mutated stored history")
	}
	if got := frameResult(t, after).ContentParts; !reflect.DeepEqual(got, []core.ToolContentPart{frame}) {
		t.Fatalf("rehydrated frame: %+v", got)
	}
	fingerprint := func(req core.Request) string {
		if req.ProviderConversation == nil {
			t.Fatal("no provider conversation")
		}
		b, err := json.Marshal(req.ProviderConversation.Messages)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if a, b := fingerprint(before), fingerprint(after); a != b {
		t.Fatalf("provider conversation changed:\n%s\n%s", a, b)
	}
}

func TestEngineStoredToolImages(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	path, ok := uploadstore.SaveImageDataToUploads(&core.ToolImageData{MediaType: "image/jpeg", Base64: "aGVsbG8="})
	if !ok {
		t.Fatal("save frame")
	}
	outside := filepath.Join(home, "private.jpg")
	if err := os.WriteFile(outside, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(filepath.Dir(path), "gone.jpg")
	stored := func(path string) core.ToolContentPart {
		return core.ToolContentPart{Type: core.ToolContentPartImageData, ImagePath: path}
	}
	inline := core.ToolContentPart{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{MediaType: "image/png", Base64: "YWJj"}}
	history := frameHistory(inline, stored(path), stored(outside), stored(missing))
	original := core.CloneParts(history[2].Parts)
	for _, indirect := range []bool{false, true} {
		req := frameRequest(t, core.Request{Messages: history, Tools: []core.ToolSpec{{Name: "view_image"}}}, indirect)
		result := frameResult(t, req)
		parts := result.ContentParts
		if len(parts) != 5 {
			t.Fatalf("indirect=%t: got %d content parts, want summary and four frames", indirect, len(parts))
		}
		if parts[0].Text != "Sampled video frames" {
			t.Errorf("first part = %q, want original summary", parts[0].Text)
		}
		if got := core.ToolResultTextContent(result); !strings.HasPrefix(got, "Sampled video frames") {
			t.Errorf("missing summary in result text: %q", got)
		}
		if indirect {
			if core.ToolResultHasImageData(result) {
				t.Error("indirect request contains image bytes")
			}
			if !strings.Contains(parts[2].Text, path) {
				t.Errorf("stored image reference missing path: %q", parts[2].Text)
			}
			if !strings.Contains(parts[2].Text, "view_image") {
				t.Errorf("missing view_image instruction: %q", parts[2].Text)
			}
		} else {
			if !reflect.DeepEqual(parts[1], inline) {
				t.Errorf("inline frame changed: %+v", parts[1])
			}
			if parts[2].ImageData == nil {
				t.Fatal("stored frame not hydrated")
			}
			if got := parts[2].ImageData.MediaType; got != "image/jpeg" {
				t.Errorf("hydrated media type = %q, want image/jpeg", got)
			}
			if got := parts[2].ImageData.Base64; got != "aGVsbG8=" {
				t.Errorf("hydrated base64 = %q, want aGVsbG8=", got)
			}
		}
		want := core.ToolContentPart{Type: core.ToolContentPartText, Text: "[image unavailable: saved tool image could not be read]"}
		for i, item := range parts[3:] {
			if item != want {
				t.Errorf("indirect=%t: part %d = %+v, want only a read failure marker", indirect, i+3, item)
			}
		}
		if !reflect.DeepEqual(original, history[2].Parts) {
			t.Fatal("mutated history")
		}
	}
}

func TestCompactionStoredToolImages(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	data := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("frame", 40000)))
	path, ok := uploadstore.SaveImageDataToUploads(&core.ToolImageData{MediaType: "image/png", Base64: data})
	if !ok {
		t.Fatal("save frame")
	}
	for _, tc := range []struct {
		name             string
		inline, indirect bool
		limit            int
		marker           string
	}{
		{"native stored", false, false, 32000, ""},
		{"native inline", true, false, 32000, ""},
		{"indirect", false, true, 32000, "[tool image omitted: text-only request]"},
		{"budget stored", false, false, 1500, "[tool image omitted: helper budget]"},
		{"budget inline", true, false, 1500, "[tool image omitted: helper budget]"},
		{"borderline text keeps turn when image omitted", false, false, 4000, "[tool image omitted: helper budget]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := core.ToolContentPart{Type: core.ToolContentPartImageData, ImagePath: path}
			if tc.inline {
				frame = core.ToolContentPart{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{MediaType: "image/png", Base64: data}}
			}
			history := frameHistory(frame)
			if tc.marker == "" {
				// History text sits near the 75% text cap; native images draw from
				// the remaining headroom without loosening text trimming.
				history[0] = core.UserText(strings.Repeat("ask ", 23500))
			} else if tc.name == "borderline text keeps turn when image omitted" {
				// Text fits right under the 75% text cap (3000 tokens); omitting
				// the image must not let its marker push the sole turn over trimBudget.
				history[0] = core.UserText(strings.Repeat("ask ", 2970))
			}
			provider := mockprovider.NewMockProvider("mock").AddTextResponse("summary")
			cfg := engine.CompactionConfig{InputLimit: tc.limit, IndirectVision: tc.indirect, RecentRawTurns: -1}
			if _, err := (engine.CompactionEnv{}).Compact(t.Context(), provider, "mock", "", history, cfg); err != nil {
				t.Fatal(err)
			}
			if len(provider.Requests) != 1 {
				t.Fatalf("summary requests = %d, want one", len(provider.Requests))
			}
			req := provider.Requests[0]
			result := frameResult(t, req)
			if len(req.Tools) != 0 {
				t.Fatalf("summary request has tools: %v", req.Tools)
			}
			wantImage := tc.marker == ""
			if got := core.ToolResultHasImageData(result); got != wantImage {
				t.Errorf("helper image present = %t, want %t", got, wantImage)
			}
			if got := core.ToolResultTextContent(result); got != "Sampled video frames"+tc.marker {
				t.Errorf("summary text = %q, want original summary followed by %q", got, tc.marker)
			}
			wire, err := json.Marshal(req.Messages)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(wire), path) {
				t.Error("summary leaked the stored path")
			}
			if strings.Contains(string(wire), "view_image") {
				t.Error("tool-free summary referenced view_image")
			}
			if got := strings.Contains(string(wire), data); got != wantImage {
				t.Errorf("encoded frame on wire = %t, want %t", got, wantImage)
			}
		})
	}
}

func TestIndirectToolImageRequiresViewImage(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	path, ok := uploadstore.SaveImageDataToUploads(&core.ToolImageData{MediaType: "image/png", Base64: "YWJj"})
	if !ok {
		t.Fatal("save frame")
	}
	history := frameHistory(core.ToolContentPart{Type: core.ToolContentPartImageData, ImagePath: path})
	view := []core.ToolSpec{{Name: "view_image"}}
	both := []core.ToolSpec{{Name: "view_image"}, {Name: "read_file"}}
	for _, tc := range []struct {
		name    string
		tools   []core.ToolSpec
		choice  core.ToolChoice
		wantRef bool
	}{
		{"available", view, core.ToolChoice{Mode: core.ToolChoiceAuto}, true},
		{"absent", nil, core.ToolChoice{Mode: core.ToolChoiceAuto}, false},
		{"other tool", []core.ToolSpec{{Name: "read_file"}}, core.ToolChoice{Mode: core.ToolChoiceAuto}, false},
		{"disabled", view, core.ToolChoice{Mode: core.ToolChoiceNone}, false},
		{"forced other", both, core.ToolChoice{Mode: core.ToolChoiceName, Name: "read_file"}, false},
		{"forced view_image", both, core.ToolChoice{Mode: core.ToolChoiceName, Name: "view_image"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A user attachment in the same history must not reintroduce the instruction.
			messages := history
			if !tc.wantRef && tc.choice.Mode != core.ToolChoiceAuto {
				messages = append([]core.Message{core.UserText("attachment")}, history...)
				messages[0].Parts = append(messages[0].Parts, core.Part{Type: core.PartImage, ImagePath: path})
			}
			req := frameRequest(t, core.Request{Messages: messages, Tools: tc.tools, ToolChoice: tc.choice}, true)
			result := frameResult(t, req)
			text := core.ToolResultTextContent(result)
			if core.ToolResultHasImageData(result) {
				t.Error("indirect request contains image bytes")
			}
			if !strings.Contains(text, "image") {
				t.Errorf("missing image reference or omission marker: %q", text)
			}
			if got := strings.Contains(text, path); got != tc.wantRef {
				t.Errorf("path present = %t, want %t: %q", got, tc.wantRef, text)
			}
			if got := strings.Contains(text, "view_image"); got != tc.wantRef {
				t.Errorf("view_image present = %t, want %t: %q", got, tc.wantRef, text)
			}
			instruction := req.Messages[0].Role == core.RoleDeveloper && strings.Contains(core.MessageText(req.Messages[0]), "view_image")
			if instruction != tc.wantRef {
				t.Fatalf("unexpected instructions: %+v", req.Messages[0])
			}
		})
	}
}
