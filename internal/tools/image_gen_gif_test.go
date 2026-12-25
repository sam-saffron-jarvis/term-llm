package tools

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestImageGenerateGIFSchema(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "")
	cfg := &config.Config{}
	cfg.Image.Provider = "chatgpt"
	for override, limit := range map[string]int{"": 16, "openai:gpt-image-2.6-flare": 64, "openai": 0, "gemini": 0, "debug": 0, "local": 0} {
		tool := NewImageGenerateTool(nil, cfg, override, nil, "", "")
		tool.serveMode = true
		props := tool.Spec().Schema["properties"].(map[string]any)
		schema, ok := props["gif"].(map[string]any)
		if ok != (limit > 0) {
			t.Fatalf("%q: gif exposed=%t", override, ok)
		}
		if !ok {
			continue
		}
		controls := schema["properties"].(map[string]any)
		if schema["additionalProperties"] != false || controls["frame_count"].(map[string]any)["maximum"] != limit || controls["frame_duration_ms"].(map[string]any)["minimum"] != 20 {
			t.Fatal(schema)
		}
	}
}

func TestImageGenerateGIFRejectsBeforeApproval(t *testing.T) {
	mgr := NewApprovalManager(NewToolPermissions())
	mgr.PromptUIFunc = func(string, bool, bool, string) (ApprovalResult, error) {
		t.Fatal("unexpected approval")
		return ApprovalResult{}, nil
	}
	cfg := &config.Config{Image: config.ImageConfig{Provider: "chatgpt", OutputDir: t.TempDir()}}
	for _, tc := range []struct{ provider, fields string }{
		{"", `"gif":{},"aspect_ratio":"16:9"`}, {"", `"gif":{},"size":"1K"`},
		{"debug", `"gif":{}`}, {"", `"gif":{},"input_image":"in.png"`}, {"", `"gif":{},"input_images":["in.png"]`},
		{"", `"gif":{"frame_count":0}`}, {"", `"gif":{"frame_count":17}`}, {"", `"gif":{"frame_duration_ms":19}`}, {"", `"gif":{"frame_duration_ms":2001}`},
		{"", `"gif":{"frames":2}`}, {"", `"gif":true`}, {"", `"gif":{},"output_path":"x.png"`}, {"", `"output_path":"x.gif"`},
	} {
		tool := NewImageGenerateTool(mgr, cfg, tc.provider, nil, "", "")
		out, err := tool.Execute(t.Context(), []byte(`{"prompt":"wave",`+tc.fields+`}`))
		must.NoErr(t, err)
		if !strings.Contains(out.Content, "INVALID_PARAMS") {
			t.Fatalf("%s: %s", tc.fields, out.Content)
		}
	}
}

func TestImageGenerateGIFServeCopy(t *testing.T) {
	frame := image.NewPaletted(image.Rect(0, 0, 3, 2), color.Palette{color.Black, color.White})
	var buf bytes.Buffer
	must.NoErr(t, gif.EncodeAll(&buf, &gif.GIF{Image: []*image.Paletted{frame, frame}, Delay: []int{20, 20}}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["output_format"] != "gif" || body["frame_count"] != nil || body["size"] != "auto" {
			t.Errorf("unexpected GIF request %v: %v", body, err)
		}
		fmt.Fprintf(w, `{"data":[{"b64_json":%q}]}`, base64.StdEncoding.EncodeToString(buf.Bytes()))
	}))
	defer srv.Close()
	must.NoErr(t, proxyclient.Register([]proxyclient.Binding{{Root: srv.URL, Token: "fixture", InferenceProfile: "openai"}}))
	cfg := &config.Config{Image: config.ImageConfig{Provider: "openai:gpt-image-2.6-sunburst", OutputDir: t.TempDir()}}
	cfg.Image.OpenAI.BaseURL = srv.URL
	cfg.Image.OpenAI.APIKey = "fixture"
	tool := NewImageGenerateTool(nil, cfg, "", nil, "", "")
	tool.serveMode = true
	target := filepath.Join(t.TempDir(), "out.gif")
	raw, err := json.Marshal(map[string]any{"prompt": "wave", "gif": map[string]any{}, "output_path": target})
	must.NoErr(t, err)
	out, err := tool.Execute(t.Context(), raw)
	must.NoErr(t, err)
	if len(out.Images) != 1 || out.Images[0] == target || !strings.Contains(out.Content, "image/gif") || !strings.Contains(out.Content, "3x2") || strings.Contains(out.Content, "input_image") {
		t.Fatal(out)
	}
	for _, path := range []string{target, out.Images[0]} {
		data, err := os.ReadFile(path)
		must.NoErr(t, err)
		if !bytes.Equal(data, buf.Bytes()) || filepath.Ext(path) != ".gif" {
			t.Fatal(path)
		}
	}
}
