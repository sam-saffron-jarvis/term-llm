package image

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/openaiapi"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

// GIFOptions requests animation. An empty object leaves timing to the provider.
type GIFOptions struct {
	FrameCount      *int `json:"frame_count,omitempty"`
	FrameDurationMS *int `json:"frame_duration_ms,omitempty"`
}

const (
	MinGIFFrames     = 2
	MinGIFDurationMS = 20
	MaxGIFDurationMS = 2000
)

// GIFFrameLimit returns zero for unverified routes. Building a tool schema must
// not load credentials, resolve deferred URLs/headers or contact a provider.
func GIFFrameLimit(cfg *config.Config, override string) int {
	if cfg == nil {
		return 0
	}
	provider, model := imageProviderModel(cfg, override)
	var root, fallback string
	switch provider {
	case "chatgpt":
		root, fallback = cfg.Image.ChatGPT.BaseURL, chatGPTImageRoot
	case "openai":
		root, fallback = cfg.Image.OpenAI.BaseURL, openaiapi.Resolve(openaiapi.Endpoint{}).BaseURL
	default:
		return 0
	}
	if pc := cfg.GetProviderConfig(provider); strings.TrimSpace(root) == "" && pc != nil && string(config.InferProviderType(provider, pc.Type)) == provider {
		root = pc.BaseURL
	}
	if config.Cred(root).IsDeferred() {
		return 0
	}
	base, err := config.ResolveBaseURL("image."+provider+".base_url", root, fallback)
	if err != nil {
		return 0
	}
	return gifFrameLimit(provider, model, base)
}

func gifFrameLimit(provider, model, base string) int {
	// Codex Images selects its own backend, independently of the requested alias.
	// Use the Codex tool's conservative limit, not the Platform API's maximum.
	binding, delegated := proxyclient.Lookup(base)
	if delegated && (binding.InferenceProfile != provider || !proxyclient.SameRoot(binding.Root, base)) {
		return 0
	}
	switch provider {
	case "chatgpt":
		if delegated || base == chatGPTImageRoot {
			return 16
		}
	case "openai":
		if (delegated || base == openaiapi.DefaultBaseURL) && (model == "gpt-image-2.6-flare" || model == "gpt-image-2.6-sunburst") {
			return 64
		}
	}
	return 0
}

// ValidateGIF checks the request before file approvals, credentials or dispatch.
func (req GenerateRequest) ValidateGIF(cfg *config.Config, override string, editing bool, output string) error {
	gifPath := strings.EqualFold(filepath.Ext(output), ".gif")
	if req.GIF == nil {
		if gifPath {
			return fmt.Errorf(".gif output requires animated GIF generation (gif object or --gif)")
		}
		return nil
	}
	if editing {
		return fmt.Errorf("GIF output is generation-only; omit input images and processing operations")
	}
	if output != "" && !gifPath {
		return fmt.Errorf("animated GIF output path must end in .gif")
	}
	return req.validateGIF(GIFFrameLimit(cfg, override))
}

func (req GenerateRequest) validateGIF(limit int) error {
	if limit == 0 {
		return fmt.Errorf("the selected image provider, model or endpoint does not support animated GIF generation")
	}
	// Codex can silently return square frames for explicit widescreen sizes.
	// Keep both routes on automatic sizing until frame budgets are portable.
	if req.Size != "" || req.AspectRatio != "" {
		return fmt.Errorf("animated GIFs use automatic sizing; omit size and aspect ratio")
	}
	if n := req.GIF.FrameCount; n != nil && (*n < MinGIFFrames || *n > limit) {
		return fmt.Errorf("gif.frame_count must be %d–%d", MinGIFFrames, limit)
	}
	if ms := req.GIF.FrameDurationMS; ms != nil && (*ms < MinGIFDurationMS || *ms > MaxGIFDurationMS) {
		return fmt.Errorf("gif.frame_duration_ms must be %d–%d", MinGIFDurationMS, MaxGIFDurationMS)
	}
	return nil
}
