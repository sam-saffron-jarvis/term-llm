package music

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/providerhttp"
)

const (
	geminiMusicBaseURL = "https://generativelanguage.googleapis.com/v1beta"
	lyriaClip          = "lyria-3-clip-preview"
	lyriaPro           = "lyria-3-pro-preview"
	lyria35            = "lyria-3.5"
)

// GeminiModels are the single-turn Gemini Developer API music models.
var GeminiModels = []string{lyriaClip, lyria35, lyriaPro}

// GeminiFormats returns the formats documented for the selected Lyria model.
func GeminiFormats(model string) []string {
	if model == lyria35 {
		return []string{"mp3", "wav"}
	}
	return []string{"mp3"}
}

type GeminiProvider struct {
	apiKey  string
	baseURL string
	client  *http.Client
}

type lyriaResponseFormat struct {
	Type     string `json:"type"`
	MimeType string `json:"mime_type"`
}

type lyriaInteraction struct {
	Status string `json:"status"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
	Steps []struct {
		Type    string `json:"type"`
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     string `json:"data"`
			MimeType string `json:"mime_type"`
		} `json:"content"`
	} `json:"steps"`
}

func (p *GeminiProvider) Generate(ctx context.Context, req Request) (*Result, error) {
	model := firstTrimmed(req.Model, lyriaClip)
	format := firstTrimmed(req.Format, "mp3")
	if err := validateLyriaRequest(req, model, format); err != nil {
		return nil, err
	}
	payload := struct {
		Model          string               `json:"model"`
		Input          string               `json:"input"`
		Store          bool                 `json:"store"`
		ResponseFormat *lyriaResponseFormat `json:"response_format,omitempty"`
	}{Model: model, Input: lyriaPrompt(req, model)}
	if format == "wav" {
		payload.ResponseFormat = &lyriaResponseFormat{Type: "audio", MimeType: "audio/wav"}
	}
	body, _, err := providerhttp.DoJSONRequest(ctx, providerhttp.JSONRequestOptions{
		Client: p.client, Method: http.MethodPost, URL: p.baseURL + "/interactions",
		Headers: http.Header{"X-Goog-Api-Key": {p.apiKey}}, Payload: payload,
		Provider: "Gemini Lyria", WrapRequestError: requestError,
		Debug: req.Debug || req.DebugRaw, RedactPayload: true, Debugf: debugLog,
		RequestLabel: "Gemini Lyria Request", ResponseLabel: "Gemini Lyria Response",
		MaxResponseBytes: 128 << 20,
	})
	if err != nil {
		return nil, err
	}
	result, err := decodeLyriaInteraction(body)
	if err != nil {
		return nil, err
	}
	if format != result.Format {
		return nil, fmt.Errorf("Lyria returned %s audio instead of requested %s; no file was written", result.Format, format)
	}
	return result, nil
}

func newGeminiProvider(apiKey, root string) *GeminiProvider {
	return &GeminiProvider{apiKey: apiKey, baseURL: root, client: &http.Client{
		Timeout:       10 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func validateLyriaRequest(req Request, model, format string) error {
	switch {
	case strings.HasPrefix(model, "lyria-realtime"):
		return fmt.Errorf("%s uses the Lyria RealTime WebSocket API, which music does not support; use %s or %s", model, lyriaClip, lyria35)
	case model == "lyria-002":
		return fmt.Errorf("%s is a Vertex AI model, not a Gemini Developer API model; use %s or %s", model, lyriaClip, lyria35)
	case model != lyriaClip && model != lyriaPro && model != lyria35:
		return fmt.Errorf("unsupported Gemini music model %q (choose %s)", model, strings.Join(GeminiModels, ", "))
	case req.QuoteOnly:
		return fmt.Errorf("--quote is only supported by Venice; no Lyria generation was requested")
	case req.Streaming:
		return fmt.Errorf("Lyria music generation does not support --streaming; Lyria RealTime uses a separate API")
	case req.Detailed || req.WithTimestamps || len(req.CompositionPlan) != 0 || req.RespectSectionsDurationsSet || req.StoreForInpainting || req.SignWithC2PA || req.Seed != "":
		return fmt.Errorf("Lyria supports single-turn prompt-based generation, not ElevenLabs-specific options")
	case req.Voice != "" || req.LanguageCode != "" || req.Speed != 0 || req.LyricsOptimizerSet:
		return fmt.Errorf("Lyria does not support Venice-specific options; describe the vocals, language, or tempo in the prompt")
	case len(req.Sections) != 0 || strings.TrimSpace(req.ExtendPath) != "":
		return fmt.Errorf("Lyria does not support ChatGPT Sound --sections-file or --extend")
	case strings.TrimSpace(req.Prompt) == "":
		return fmt.Errorf("prompt is required")
	case format != "mp3" && (format != "wav" || model != lyria35):
		return fmt.Errorf("unsupported format %q for %s (MP3 is supported for all Lyria models; WAV requires %s)", format, model, lyria35)
	case req.DurationSeconds < 0:
		return fmt.Errorf("duration must be non-negative")
	case model == lyriaClip && req.DurationSeconds != 0 && req.DurationSeconds != 30:
		return fmt.Errorf("%s always generates 30 seconds; use %s to request a different duration", model, lyria35)
	case req.ForceInstrumental && strings.TrimSpace(req.LyricsPrompt) != "":
		return fmt.Errorf("--force-instrumental cannot be combined with custom lyrics for Lyria")
	}
	return nil
}

func lyriaPrompt(req Request, model string) string {
	prompt := strings.TrimSpace(req.Prompt)
	if req.DurationSeconds > 0 && model != lyriaClip {
		prompt += fmt.Sprintf("\n\nAim for a duration of %d seconds.", req.DurationSeconds)
	}
	if req.ForceInstrumental {
		prompt += "\n\nInstrumental only, no vocals."
	}
	if lyrics := strings.TrimSpace(req.LyricsPrompt); lyrics != "" {
		prompt += "\n\nUse these lyrics:\n" + lyrics
	}
	return prompt
}

func decodeLyriaInteraction(body []byte) (*Result, error) {
	var interaction lyriaInteraction
	if err := json.Unmarshal(body, &interaction); err != nil {
		return nil, fmt.Errorf("decode Lyria response: %w", err)
	}
	if interaction.Status != "" && interaction.Status != "completed" {
		if len(interaction.Errors) != 0 && interaction.Errors[0].Message != "" {
			return nil, fmt.Errorf("Lyria interaction %s: %s", interaction.Status, interaction.Errors[0].Message)
		}
		return nil, fmt.Errorf("Lyria interaction ended with status %q", interaction.Status)
	}
	var text []string
	var data, mimeType string
	for _, step := range interaction.Steps {
		if step.Type != "model_output" {
			continue
		}
		for _, block := range step.Content {
			if block.Type == "text" && block.Text != "" {
				text = append(text, block.Text)
			} else if block.Type == "audio" && block.Data != "" {
				data, mimeType = block.Data, normalizeMime(block.MimeType)
			}
		}
	}
	if data == "" {
		return nil, fmt.Errorf("Lyria response did not contain inline audio")
	}
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return nil, fmt.Errorf("decode Lyria audio: %w", err)
	}
	if mimeType == "" {
		mimeType = http.DetectContentType(decoded)
	}
	format := formatFromContentType(mimeType)
	if format != "mp3" && format != "wav" {
		return nil, fmt.Errorf("unsupported Lyria audio MIME type %q", mimeType)
	}
	result := &Result{Data: decoded, MimeType: mimeType, Format: format}
	if len(text) != 0 {
		result.Metadata, err = json.Marshal(map[string][]string{"text": text})
		if err != nil {
			return nil, fmt.Errorf("encode Lyria metadata: %w", err)
		}
	}
	return result, nil
}
