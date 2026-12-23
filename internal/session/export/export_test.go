package export

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
)

func TestExportToMarkdown_BasicSession(t *testing.T) {
	sess := &session.Session{
		ID:        "abc123def456",
		Name:      "Test Session",
		Provider:  "anthropic",
		Model:     "claude-sonnet-4",
		Mode:      session.ModeChat,
		Agent:     "default",
		CWD:       "/home/user/project",
		CreatedAt: time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
		UserTurns: 2,
		LLMTurns:  3,
		ToolCalls: 5,
	}

	messages := []session.Message{
		{
			Role:        core.RoleUser,
			Parts:       []core.Part{{Type: core.PartText, Text: "Hello, how are you?"}},
			TextContent: "Hello, how are you?",
		},
		{
			Role:        core.RoleAssistant,
			Parts:       []core.Part{{Type: core.PartText, Text: "I'm doing well, thank you!"}},
			TextContent: "I'm doing well, thank you!",
		},
	}

	result := ToMarkdown(sess, messages, Options{})

	// Check title
	if !strings.Contains(result, "# Session: Test Session") {
		t.Error("expected session title in output")
	}

	// Check setup table
	if !strings.Contains(result, "| **Agent** | default |") {
		t.Error("expected agent in setup table")
	}
	if !strings.Contains(result, "| **Provider** | anthropic |") {
		t.Error("expected provider in setup table")
	}
	if !strings.Contains(result, "| **Model** | claude-sonnet-4 |") {
		t.Error("expected model in setup table")
	}

	// Check conversation
	if !strings.Contains(result, "### User") {
		t.Error("expected user section")
	}
	if !strings.Contains(result, "Hello, how are you?") {
		t.Error("expected user message content")
	}
	if !strings.Contains(result, "### Assistant") {
		t.Error("expected assistant section")
	}
	if !strings.Contains(result, "I'm doing well, thank you!") {
		t.Error("expected assistant message content")
	}
}

func TestExportToMarkdown_SystemMessage(t *testing.T) {
	sess := &session.Session{
		ID:        "abc123",
		Provider:  "openai",
		Model:     "gpt-4",
		CreatedAt: time.Now(),
	}

	messages := []session.Message{
		{
			Role:        core.RoleSystem,
			Parts:       []core.Part{{Type: core.PartText, Text: "You are a helpful assistant."}},
			TextContent: "You are a helpful assistant.",
		},
		{
			Role:        core.RoleUser,
			Parts:       []core.Part{{Type: core.PartText, Text: "Hi"}},
			TextContent: "Hi",
		},
	}

	// Without IncludeSystem
	result := ToMarkdown(sess, messages, Options{IncludeSystem: false})
	if strings.Contains(result, "### System") {
		t.Error("system message should not appear when IncludeSystem is false")
	}

	// With IncludeSystem
	result = ToMarkdown(sess, messages, Options{IncludeSystem: true})
	if !strings.Contains(result, "### System") {
		t.Error("system message should appear when IncludeSystem is true")
	}
	if !strings.Contains(result, "You are a helpful assistant.") {
		t.Error("system message content should appear")
	}
}

func TestExportToMarkdown_ToolCalls(t *testing.T) {
	sess := &session.Session{
		ID:        "abc123",
		Provider:  "anthropic",
		Model:     "claude-sonnet-4",
		CreatedAt: time.Now(),
		ToolCalls: 1,
	}

	args, _ := json.Marshal(map[string]string{"command": "ls -la"})

	messages := []session.Message{
		{
			Role: core.RoleAssistant,
			Parts: []core.Part{
				{Type: core.PartText, Text: "Let me check the files."},
				{
					Type: core.PartToolCall,
					ToolCall: &core.ToolCall{
						ID:        "call_123",
						Name:      "shell",
						Arguments: args,
					},
				},
			},
			TextContent: "Let me check the files.",
		},
		{
			Role: core.RoleTool,
			Parts: []core.Part{
				{
					Type: core.PartToolResult,
					ToolResult: &core.ToolResult{
						ID:      "call_123",
						Name:    "shell",
						Content: "file1.txt\nfile2.txt",
					},
				},
			},
		},
	}

	result := ToMarkdown(sess, messages, Options{})

	// Check tool call is rendered
	if !strings.Contains(result, "<summary>shell</summary>") {
		t.Error("expected tool call summary")
	}
	if !strings.Contains(result, `"command": "ls -la"`) {
		t.Error("expected tool call arguments")
	}
	if !strings.Contains(result, "**Result:**") {
		t.Error("expected tool result")
	}
	if !strings.Contains(result, "file1.txt") {
		t.Error("expected tool result content")
	}

	// Verify no duplicate tool calls (the tool should only appear once, with result)
	count := strings.Count(result, "<summary>shell</summary>")
	if count != 1 {
		t.Errorf("expected exactly 1 tool call block, got %d", count)
	}
}

func TestExportToMarkdown_TableEscaping(t *testing.T) {
	sess := &session.Session{
		ID:        "abc123",
		Provider:  "provider|with|pipes",
		Model:     "model\nwith\nnewlines",
		Agent:     "agent|test",
		CWD:       "/path/with|pipe",
		CreatedAt: time.Now(),
	}

	result := ToMarkdown(sess, nil, Options{})

	// Check pipes are escaped
	if strings.Contains(result, "provider|with") && !strings.Contains(result, `provider\|with`) {
		t.Error("pipes in provider should be escaped")
	}

	// Check newlines are replaced
	if strings.Contains(result, "model\nwith") {
		t.Error("newlines in model should be replaced with spaces")
	}
}

func TestExportToMarkdown_ShortID(t *testing.T) {
	// Use a properly formatted session ID (YYYYMMDD-HHMMSS-random)
	sess := &session.Session{
		ID:        "20240115-143052-a1b2c3",
		Name:      "", // No name, should use short ID
		Provider:  "anthropic",
		Model:     "claude",
		CreatedAt: time.Now(),
	}

	result := ToMarkdown(sess, nil, Options{})

	// ShortID returns "YYMMDD-HHMM" format (240115-1430)
	if !strings.Contains(result, "# Session: 240115-1430") {
		t.Errorf("expected short ID in title when name is empty, got: %s", result[:100])
	}
}

func TestFormatCount(t *testing.T) {
	tests := []struct {
		input    int
		expected string
	}{
		{0, "0"},
		{500, "500"},
		{999, "999"},
		{1000, "1K"},
		{1500, "1.5K"},
		{2000, "2K"},
		{10000, "10K"},
		{100000, "100K"},
		{1000000, "1M"},
		{1500000, "1.5M"},
		{2000000, "2M"},
	}

	for _, tt := range tests {
		result := formatCount(tt.input)
		if result != tt.expected {
			t.Errorf("formatCount(%d) = %s, want %s", tt.input, result, tt.expected)
		}
	}
}

func TestFormatTokens(t *testing.T) {
	tests := []struct {
		input, output int
		expected      string
	}{
		{0, 0, "-"},
		{1000, 500, "1K in / 500 out"},
		{45000, 12000, "45K in / 12K out"},
	}

	for _, tt := range tests {
		result := formatTokens(tt.input, tt.output)
		if result != tt.expected {
			t.Errorf("formatTokens(%d, %d) = %s, want %s", tt.input, tt.output, result, tt.expected)
		}
	}
}

func TestEscapeTableCell(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"normal text", "normal text"},
		{"text|with|pipes", `text\|with\|pipes`},
		{"text\nwith\nnewlines", "text with newlines"},
		{"mixed|pipe\nand\nnewline", `mixed\|pipe and newline`},
	}

	for _, tt := range tests {
		result := escapeTableCell(tt.input)
		if result != tt.expected {
			t.Errorf("escapeTableCell(%q) = %q, want %q", tt.input, result, tt.expected)
		}
	}
}

func TestExportToMarkdownReasoningOptions(t *testing.T) {
	sess := &session.Session{ID: "sess-reasoning", Provider: "mock", Model: "model", CreatedAt: time.Now()}
	messages := []session.Message{{
		Role: core.RoleAssistant,
		Parts: []core.Part{{
			Type:                      core.PartText,
			Text:                      "Final answer.",
			ReasoningContent:          "**Inspecting repo**\n\nChecking files.",
			ReasoningKind:             core.ReasoningKindSummary,
			ReasoningSummaryTitle:     "Inspecting repo",
			ReasoningEncryptedContent: "encrypted-secret",
		}},
		TextContent: "Final answer.",
	}}

	withoutReasoning := ToMarkdown(sess, messages, Options{})
	if strings.Contains(withoutReasoning, "Reasoning summary") || strings.Contains(withoutReasoning, "Checking files") {
		t.Fatalf("reasoning summary should be excluded by default, got %q", withoutReasoning)
	}
	if strings.Contains(withoutReasoning, "encrypted-secret") {
		t.Fatalf("encrypted reasoning must never export, got %q", withoutReasoning)
	}

	withSummary := ToMarkdown(sess, messages, Options{IncludeReasoningSummaries: true})
	if !strings.Contains(withSummary, "_Reasoning summary: Inspecting repo_") || !strings.Contains(withSummary, "Checking files.") {
		t.Fatalf("expected reasoning summary in export, got %q", withSummary)
	}
	if strings.Contains(withSummary, "encrypted-secret") {
		t.Fatalf("encrypted reasoning must never export, got %q", withSummary)
	}
}

func TestExportToMarkdownLegacyEmptyKindReasoningExportsAsSummary(t *testing.T) {
	sess := &session.Session{ID: "sess-legacy-reasoning", Provider: "mock", Model: "model", CreatedAt: time.Now()}
	messages := []session.Message{{
		Role: core.RoleAssistant,
		Parts: []core.Part{{
			Type:             core.PartText,
			Text:             "Final answer.",
			ReasoningContent: "**Legacy plan**\n\nOlder saved summary.",
		}},
		TextContent: "Final answer.",
	}}

	withSummary := ToMarkdown(sess, messages, Options{IncludeReasoningSummaries: true})
	if !strings.Contains(withSummary, "_Reasoning summary: Legacy plan_") || !strings.Contains(withSummary, "Older saved summary.") {
		t.Fatalf("expected legacy empty-kind reasoning to export as summary, got %q", withSummary)
	}
}

func TestExportToMarkdownRawReasoningRequiresExplicitOption(t *testing.T) {
	sess := &session.Session{ID: "sess-raw", Provider: "mock", Model: "model", CreatedAt: time.Now()}
	messages := []session.Message{{
		Role: core.RoleAssistant,
		Parts: []core.Part{{
			Type:             core.PartText,
			Text:             "Final answer.",
			ReasoningContent: "raw chain",
			ReasoningKind:    core.ReasoningKindRaw,
		}},
		TextContent: "Final answer.",
	}}

	withoutRaw := ToMarkdown(sess, messages, Options{IncludeReasoningSummaries: true})
	if strings.Contains(withoutRaw, "raw chain") || strings.Contains(withoutRaw, "Raw reasoning") {
		t.Fatalf("raw reasoning should be excluded without explicit raw option, got %q", withoutRaw)
	}

	withRaw := ToMarkdown(sess, messages, Options{IncludeRawReasoning: true})
	if !strings.Contains(withRaw, "_Raw reasoning (explicitly included):_") || !strings.Contains(withRaw, "raw chain") {
		t.Fatalf("expected raw reasoning with explicit option, got %q", withRaw)
	}
}

func TestExportToMarkdownNeverExportsProviderReplay(t *testing.T) {
	sess := &session.Session{ID: "sess-replay", Provider: "openai", Model: "gpt-5.6-sol", CreatedAt: time.Now()}
	messages := []session.Message{{
		Role: core.RoleAssistant,
		Parts: []core.Part{
			{Type: core.PartText, Text: "Visible answer."},
			{Type: core.PartProviderReplay, ProviderReplay: &core.ProviderReplayItem{Raw: json.RawMessage(`{"type":"reasoning","encrypted_content":"opaque-secret"}`)}},
		},
		TextContent: "Visible answer.",
	}}

	got := ToMarkdown(sess, messages, Options{IncludeReasoningSummaries: true, IncludeRawReasoning: true})
	if !strings.Contains(got, "Visible answer.") {
		t.Fatalf("visible answer missing from export: %q", got)
	}
	if strings.Contains(got, "opaque-secret") || strings.Contains(got, "provider_replay") {
		t.Fatalf("provider replay leaked into export: %q", got)
	}
}

func TestExportPreservesOrderedScriptEmissions(t *testing.T) {
	const receipt = `{"cell_id":"cell-1","status":"completed","state_committed":true}`
	png := testPNG(t, 4, 4, true)
	sum := sha256.Sum256(png)
	dir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dir)
	uploads := filepath.Join(dir, "term-llm", "uploads")
	if err := os.MkdirAll(uploads, 0o700); err != nil {
		t.Fatal(err)
	}
	materialized := filepath.Join(uploads, fmt.Sprintf("uploaded_image_%x.png", sum[:16]))
	legacyPNG := testPNG(t, 5, 4, true)
	legacySum := sha256.Sum256(legacyPNG)
	legacy := filepath.Join(uploads, fmt.Sprintf("uploaded_image_%x.png", legacySum[:16]))
	artifact := filepath.Join(dir, "artifact.png")
	for path, data := range map[string][]byte{
		materialized: png,
		legacy:       legacyPNG,
		artifact:     testPNG(t, 6, 4, true),
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	result := &core.ToolResult{
		ID: "call-1", Name: "spawn_script", Content: receipt, PreserveJSON: true,
		Images: []string{legacy, materialized},
		Media:  []core.MediaArtifact{{SourcePath: artifact, MediaType: "image/png", Caption: "Unrelated artifact"}},
		ContentParts: []core.ToolContentPart{
			{Type: core.ToolContentPartText, Text: "before the image"},
			{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{
				MediaType: "image/png", Base64: base64.StdEncoding.EncodeToString(png), Width: 4, Height: 4,
			}},
			{Type: core.ToolContentPartText, Text: "\nafter the image"},
			{Type: core.ToolContentPartText, Text: "\n" + receipt},
		},
	}
	sess := &session.Session{ID: "script-export"}
	toolMessage := session.Message{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: result}}}
	stored, err := toolMessage.PartsJSONForStorage(true)
	if err != nil {
		t.Fatal(err)
	}
	storedMessage := session.Message{Role: core.RoleTool}
	if err := storedMessage.SetPartsFromJSON(stored); err != nil {
		t.Fatal(err)
	}
	if len(storedMessage.Parts) != 1 || storedMessage.Parts[0].ToolResult == nil || len(storedMessage.Parts[0].ToolResult.ContentParts) != 4 {
		t.Fatal("missing stored script output")
	}
	item := storedMessage.Parts[0].ToolResult.ContentParts[1]
	if item.ImagePath != materialized || item.ImageData == nil || item.ImageData.Base64 != "" {
		t.Fatalf("expected a stored script upload: %+v", item)
	}
	stripped, _ := StripToolActivity([]session.Message{storedMessage})
	if len(stripped) != 1 || len(stripped[0].Parts) != 3 || stripped[0].Parts[2].ImagePath != materialized {
		t.Fatalf("tool-stripped share lost the materialized image: %#v", stripped)
	}
	for name, messages := range map[string][]session.Message{"stored": {storedMessage}, "stripped": stripped} {
		files, err := ShareBundle(sess, messages, Options{Images: ImagesNone})
		if err != nil || len(files) != 2 {
			t.Fatalf("%s: expected only HTML and Markdown: %d files, %v", name, len(files), err)
		}
		for _, file := range files {
			if strings.Contains(string(file.Content), "data:image/") || strings.Contains(string(file.Content), "uploaded_image_") {
				t.Errorf("%s: image leaked into %s with ExportImagesNone", name, file.Name)
			}
		}
	}
	shared, err := ToHTML(sess, stripped, Options{})
	if err != nil || strings.Count(shared, "data:image/png;base64,") != 3 {
		t.Fatalf("stripped share lost a displayed image: %v", err)
	}
	for _, tc := range []struct {
		name     string
		messages []session.Message
	}{
		{"matched", []session.Message{
			{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: result.ID, Name: result.Name}}}},
			toolMessage,
		}},
		{"orphan", []session.Message{toolMessage}},
		{"stored", []session.Message{storedMessage}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files, err := ShareBundle(sess, tc.messages, Options{Images: ImagesAssets, AssetMediaTypes: []string{"image/png"}})
			if err != nil {
				t.Fatal(err)
			}
			inline, err := ToHTML(sess, tc.messages, Options{})
			if err != nil {
				t.Fatal(err)
			}
			outputs := map[string]string{
				"local Markdown": ToMarkdown(sess, tc.messages, Options{}),
				"inline HTML":    inline,
			}
			for _, file := range files {
				if file.Name == "index.html" || file.Name == "session.md" {
					outputs[file.Name] = string(file.Content)
				}
			}
			for _, output := range []struct{ name, image, receipt, imageRef, artifactRef, legacyRef string }{
				{"local Markdown", "Tool image omitted", receipt, "Tool image omitted", "", ""},
				{"session.md", "![Tool image](assets/", receipt, "](assets/", "![Unrelated artifact](assets/", "![Image](assets/"},
				{"index.html", `alt="Tool image"`, html.EscapeString(receipt), `src="assets/`, `alt="Unrelated artifact"`, `alt="Image"`},
				{"inline HTML", `alt="Tool image"`, html.EscapeString(receipt), `src="data:image/png;base64,`, `alt="Unrelated artifact"`, `alt="Image"`},
			} {
				t.Run(output.name, func(t *testing.T) {
					text := outputs[output.name]
					wantImages := 1
					if output.artifactRef != "" {
						wantImages = 3
					}
					if n := strings.Count(text, output.imageRef); n != wantImages {
						t.Errorf("got %d image references; want %d", n, wantImages)
					}
					if n := strings.Count(text, output.receipt); n != 1 {
						t.Errorf("receipt appears %d times; want once", n)
					}
					wantOrder := []string{"before the image", output.image, "after the image", output.receipt}
					if output.artifactRef != "" {
						wantOrder = append(wantOrder, output.artifactRef, output.legacyRef)
					}
					for _, want := range wantOrder {
						_, rest, ok := strings.Cut(text, want)
						if !ok {
							t.Fatalf("missing or out-of-order output %q", want)
						}
						text = rest
					}
				})
			}
		})
	}
}

func requireExportImageUnavailableWithMedia(t *testing.T, messages []session.Message, media []core.MediaArtifact, wantOmission bool) {
	t.Helper()
	sess := &session.Session{ID: "unsafe-alias"}
	opts := Options{Media: media}
	inline, err := ToHTML(sess, messages, opts)
	if err != nil {
		t.Fatal(err)
	}
	bundleOpts := Options{Images: ImagesAssets, AssetMediaTypes: []string{"image/png"}, Media: media}
	files, err := ShareBundle(sess, messages, bundleOpts)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Errorf("unexpected image asset in bundle: %d files", len(files))
	}
	bundle := bundleByName(files)
	for name, text := range map[string]string{
		"HTML": inline, "Markdown": ToMarkdown(sess, messages, opts),
		"index.html": string(bundle["index.html"].Content), "session.md": string(bundle["session.md"].Content),
	} {
		for _, leak := range []string{"data:image/", "<img ", "](assets/", "private.png", "uploaded_image_"} {
			if strings.Contains(text, leak) {
				t.Errorf("%s: unsafe image leaked via %q", name, leak)
			}
		}
		if wantOmission && name != "Markdown" && strings.Count(strings.ToLower(text), "image omitted") != 1 {
			t.Errorf("%s: expected exactly one image omission", name)
		}
	}
}

func requireExportImageUnavailable(t *testing.T, messages []session.Message, wantOmission bool) {
	t.Helper()
	requireExportImageUnavailableWithMedia(t, messages, nil, wantOmission)
}

func TestExportStoredToolImageRejectsUnsafeAliases(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	uploads := filepath.Join(home, "term-llm", "uploads")
	if err := os.MkdirAll(uploads, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(home, "private.png")
	if err := os.WriteFile(outside, testPNG(t, 3, 4, true), 0o600); err != nil {
		t.Fatal(err)
	}
	// Historical user parts may have no metadata. This ordinary local path
	// would be valid for a generated image but is never a user upload.
	user := session.Message{Role: core.RoleUser, Parts: []core.Part{{Type: core.PartImage, ImagePath: outside}}}
	requireExportImageUnavailable(t, []session.Message{user}, true)
	png := testPNG(t, 4, 4, true)
	sum := sha256.Sum256(png)
	alias := filepath.Join(uploads, fmt.Sprintf("uploaded_image_%x.png", sum[:16]))
	for _, tc := range []struct {
		name, tool, path string
		aliasOnly        bool
	}{
		{"outside", "spawn_script", outside, false},
		{"missing", "spawn_script", filepath.Join(uploads, "missing.png"), false},
		{"non-script", "view_image", outside, false},
		{"replaced", "spawn_script", alias, false},
		{"alias only", "spawn_script", alias, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.path == alias {
				if err := os.WriteFile(alias, png, 0o600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Remove(alias) })
			}
			part := core.ToolContentPart{Type: core.ToolContentPartImageData, ImagePath: tc.path}
			result := &core.ToolResult{Name: tc.tool, Images: []string{tc.path}}
			if !tc.aliasOnly {
				result.ContentParts = []core.ToolContentPart{part}
			}
			messages := []session.Message{
				{ID: 1, Sequence: 1, Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: result}}},
				shareTestMessage(2, 2, core.RoleAssistant, "answer", ""),
			}
			source := toolContentImageSource(part)
			stripped, _ := StripToolActivity(messages)
			response, err := SelectShareMessages(messages, 2, session.ShareScopeResponse)
			if err != nil {
				t.Fatal(err)
			}
			if tc.path == alias {
				if err := os.Remove(alias); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, alias); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
				user.Parts[0].ImagePath = alias
				requireExportImageUnavailable(t, []session.Message{user}, true)
			}
			if _, err := readExportImageSource(source); err == nil {
				t.Error("ordered source read an unsafe upload")
			}
			requireExportImageUnavailable(t, messages, true)
			requireExportImageUnavailable(t, stripped, tc.path == alias)
			requireExportImageUnavailable(t, response, tc.path == alias)
		})
	}
}

func TestExportStoredToolImageSources(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	stored := filepath.Join(home, "term-llm", "uploads", "frame.png")
	outside := filepath.Join(home, "generated.png")
	if err := os.MkdirAll(filepath.Dir(stored), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{stored, outside} {
		if err := os.WriteFile(path, testPNG(t, 3, 4, true), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	images := newExportImages(Options{})
	// A separate legacy result can legitimately render a local generated
	// image. That cache entry is not authority for an ordered tool image.
	legacy := images.resolve(exportImageSource{Path: outside})
	if legacy.Omitted {
		t.Fatal("legacy generated image was omitted")
	}
	part := core.ToolContentPart{Type: core.ToolContentPartImageData, ImagePath: outside}
	if !images.resolve(toolContentImageSource(part)).Omitted {
		t.Fatal("unsafe tool image reused an unrestricted cached result")
	}
	part.ImagePath = stored
	if got := images.resolve(toolContentImageSource(part)); got.URL != legacy.URL {
		t.Fatal("path-only tool image did not resolve to the saved PNG")
	}
	part.ImageData = &core.ToolImageData{MediaType: "image/png", Base64: base64.StdEncoding.EncodeToString(testPNG(t, 5, 6, true))}
	if got := images.resolve(toolContentImageSource(part)); got.Omitted || got.URL == legacy.URL {
		t.Fatal("inline bytes did not take precedence over a different upload")
	}
}

func TestExportCodeModeMediaImageCollision(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	outside := filepath.Join(home, "private.png")
	if err := os.WriteFile(outside, testPNG(t, 3, 4, true), 0o600); err != nil {
		t.Fatal(err)
	}
	// A legacy alias outside the current uploads namespace needs the provenance
	// from Images even when the unreferenced media item is encountered first.
	alias := filepath.Join(home, "alias.png")
	if err := os.Symlink(outside, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	result := &core.ToolResult{
		Name: "spawn_script", Images: []string{alias},
		Media: []core.MediaArtifact{{SourcePath: alias, MediaType: "image/png"}},
	}
	messages := []session.Message{
		{ID: 1, Sequence: 1, Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: result}}},
		shareTestMessage(2, 2, core.RoleAssistant, "answer", ""),
	}
	stripped, strippedMedia := StripToolActivity(messages)
	requireExportImageUnavailableWithMedia(t, messages, nil, true)
	requireExportImageUnavailableWithMedia(t, stripped, strippedMedia, true)

	// Same collision when the artifact carries a term-llm-media:// reference
	// rendered inside assistant prose (both full transcript and stripped share),
	// including non-image MIME types that Markdown export still treats as images.
	for _, mediaType := range []string{"image/png", "application/octet-stream"} {
		const ref = "abcdef0123456789abcdef0123456789"
		refResult := &core.ToolResult{
			Name: "spawn_script", Images: []string{alias},
			Media: []core.MediaArtifact{{Reference: ref, SourcePath: alias, MediaType: mediaType, Name: "secret"}},
		}
		refMessages := []session.Message{
			{ID: 1, Sequence: 1, Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: refResult}}},
			shareTestMessage(2, 2, core.RoleAssistant, "See ![secret](term-llm-media://"+ref+")", ""),
		}
		refStripped, refStrippedMedia := StripToolActivity(refMessages)
		refResponse, err := SelectShare(refMessages, 2, session.ShareScopeResponse)
		if err != nil {
			t.Fatal(err)
		}
		requireExportImageUnavailableWithMedia(t, refMessages, nil, true)
		requireExportImageUnavailableWithMedia(t, refStripped, refStrippedMedia, true)
		requireExportImageUnavailableWithMedia(t, refResponse.Messages, refResponse.Media, true)
	}
}
