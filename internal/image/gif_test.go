package image

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/openaiapi"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestGIFFrameLimit(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "")
	cfg := &config.Config{}
	cfg.Image.Provider = "openai"
	cfg.Image.OpenAI.Model = "gpt-image-2.6-flare"
	check := func(override string, want int) {
		t.Helper()
		if got := GIFFrameLimit(cfg, override); got != want {
			t.Fatalf("%q: got %d, want %d", override, got, want)
		}
	}
	check("", 64)
	check("openai:gpt-image-2", 0)
	check("openai:gpt-image-2.6-sunburst", 64)
	check("openai:gpt-image-2.6-unverified", 0)
	check("local:gpt-image-2.6-flare", 0)
	check("chatgpt", 16)
	t.Setenv("OPENAI_BASE_URL", "https://custom.invalid/v1")
	check("", 0)
	cfg.Providers = map[string]config.ProviderConfig{"openai": {BaseURL: openaiapi.DefaultBaseURL}, "chatgpt": {BaseURL: "https://custom.invalid/v1"}}
	check("", 64)
	check("chatgpt", 0)
	cfg.Image.OpenAI.BaseURL = "file:///unused"
	check("", 0)
	const relay = "https://gif-relay.invalid/codex"
	cfg.Image.ChatGPT.BaseURL = relay
	must.NoErr(t, proxyclient.Register([]proxyclient.Binding{{Root: relay, Token: "fixture", InferenceProfile: "chatgpt"}}))
	check("chatgpt", 16)
	cfg.Image.OpenAI.BaseURL = relay
	check("", 0)
	cfg.Image.ChatGPT.BaseURL = relay + "/other"
	check("chatgpt", 0)
}

func gifFixture(t *testing.T, n int) []byte {
	t.Helper()
	var animation gif.GIF
	for i := range n {
		frame := image.NewPaletted(image.Rect(0, 0, 2, 1), color.Palette{color.Black, color.White})
		frame.Pix[i%2] = 1
		animation.Image = append(animation.Image, frame)
		animation.Delay = append(animation.Delay, 20)
	}
	var buf bytes.Buffer
	must.NoErr(t, gif.EncodeAll(&buf, &animation))
	return buf.Bytes()
}

func TestGIFGenerationWire(t *testing.T) {
	frames, ms := 2, 200
	animated := gifFixture(t, frames)
	for _, provider := range []string{"chatgpt", "openai"} {
		t.Run(provider, func(t *testing.T) {
			var body map[string]any
			response := animated
			calls := 0
			transport := func(r *http.Request) (*http.Response, error) {
				calls++
				body = nil
				must.NoErr(t, json.NewDecoder(r.Body).Decode(&body))
				return chatGPTImageSuccess(response), nil
			}
			var p ImageProvider
			if provider == "chatgpt" {
				chat := newMockChatGPTProvider(transport)
				chat.generateEndpoint = chatGPTImageGenerateEndpoint
				p = chat
			} else {
				old := openaiHTTPClient
				t.Cleanup(func() { openaiHTTPClient = old })
				openaiHTTPClient = &http.Client{Transport: openAIImageRoundTripper(transport)}
				p = NewOpenAIProviderWithEndpoint("fixture", "gpt-image-2.6-flare", openaiapi.Endpoint{BaseURL: openaiapi.DefaultBaseURL})
			}
			for _, options := range []*GIFOptions{{}, {FrameCount: &frames, FrameDurationMS: &ms}} {
				result, err := p.Generate(t.Context(), GenerateRequest{Prompt: "wave", GIF: options})
				must.NoErr(t, err)
				if result.animation == nil || len(result.animation.Image) != frames || result.MimeType != "image/gif" || !bytes.Equal(result.Data, animated) || body["output_format"] != "gif" || body["size"] != "auto" || body["gif"] != nil {
					t.Fatalf("unexpected GIF result or payload: %v", body)
				}
				if options.FrameCount == nil {
					if body["frame_count"] != nil || body["frame_duration_ms"] != nil {
						t.Fatal(body)
					}
				} else if body["frame_count"] != float64(frames) || body["frame_duration_ms"] != float64(ms) {
					t.Fatal(body)
				}
			}
			response = []byte("\x89PNG\r\n\x1a\n")
			if _, err := p.Generate(t.Context(), GenerateRequest{GIF: &GIFOptions{}}); err == nil || calls != 3 {
				t.Fatal("PNG accepted or request retried")
			}
			_, err := p.Generate(t.Context(), GenerateRequest{Prompt: "still"})
			must.NoErr(t, err)
			if body["frame_count"] != nil || body["frame_duration_ms"] != nil || (provider == "chatgpt" && body["output_format"] != nil) || (provider == "openai" && body["output_format"] != "png") {
				t.Fatal(body)
			}
		})
	}
}

func TestGIFValidationAndSave(t *testing.T) {
	data := gifFixture(t, 2)
	oversized := bytes.Clone(data)
	copy(oversized[6:10], "\xff\xff\xff\xff")
	for _, bad := range [][]byte{gifFixture(t, 1), gifFixture(t, 65), data[:len(data)-1], oversized, []byte("GIF89a")} {
		if _, err := decodeAnimation(bad); err == nil {
			t.Fatal("accepted invalid or excessive animation")
		}
	}
	path, err := SaveImage(data, t.TempDir(), "wave")
	must.NoErr(t, err)
	saved, err := os.ReadFile(path)
	must.NoErr(t, err)
	if filepath.Ext(path) != ".gif" || !bytes.Equal(saved, data) {
		t.Fatal("lost animation or extension")
	}
}
