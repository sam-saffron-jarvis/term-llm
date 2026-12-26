package music

import (
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/providerspec"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

// IsChatGPTProvider reports whether name selects the built-in ChatGPT provider
// or a configured ChatGPT account alias.
func IsChatGPTProvider(cfg *config.Config, name string) bool {
	if cfg != nil {
		if pc := cfg.GetProviderConfig(name); pc != nil {
			return config.InferProviderType(name, pc.Type) == config.ProviderTypeChatGPT
		}
	}
	return name == "chatgpt"
}

// NewConfiguredChatGPTProvider resolves ChatGPT Sound using either an explicitly
// granted chatgpt-backend credential-proxy companion route (fail closed, never
// falling back to direct OAuth) or the user's local ChatGPT login.
func NewConfiguredChatGPTProvider(cfg *config.Config, name string) (*ChatGPTProvider, error) {
	if cfg == nil || !IsChatGPTProvider(cfg, name) {
		return nil, fmt.Errorf("provider %q is not configured with type chatgpt", name)
	}
	if cfg.ProviderDisabled(name) {
		return nil, fmt.Errorf("provider %q is disabled in config", name)
	}
	if err := cfg.ProviderNotEnabledError(name); err != nil {
		return nil, err
	}
	if cfg.ProviderProxyUnavailable(name) {
		return nil, fmt.Errorf("ChatGPT provider %q has no available credential proxy route", name)
	}
	pc := cfg.Providers[name]
	_, bound := proxyclient.Lookup(pc.BaseURL)
	if pc.ProxyBinding != "" || bound {
		if pc.ProxyBinding != "" && pc.ProxyBinding != pc.BaseURL {
			return nil, fmt.Errorf("ChatGPT provider %q has an invalid credential proxy binding", name)
		}
		b, ok := proxyclient.Lookup(pc.BaseURL)
		if !ok || b.Kind != "chatgpt" {
			return nil, fmt.Errorf("ChatGPT provider %q is missing a valid credential proxy binding; no direct fallback", name)
		}
		sibling, ok := proxyclient.Related(pc.BaseURL, "chatgpt-backend")
		if !ok {
			return nil, fmt.Errorf("ChatGPT Sound needs an explicit chatgpt-backend proxy grant; no direct fallback")
		}
		creds, err := credentials.GetChatGPTCredentialsForEndpoint(sibling.Root)
		if err != nil || !creds.Delegated() {
			return nil, fmt.Errorf("ChatGPT Sound could not resolve delegated chatgpt-backend credentials; no direct fallback")
		}
		return newChatGPTProvider(sibling.Root, creds, true, nil), nil
	}

	root := chatGPTBackendBaseURL
	if strings.TrimSpace(pc.BaseURL) != "" {
		resolved, err := config.ResolveBaseURL("providers."+name+".base_url", pc.BaseURL, chatGPTBackendBaseURL)
		if err != nil {
			return nil, err
		}
		root = strings.TrimSuffix(resolved, "/codex")
	}
	creds, err := loadChatGPTMusicCreds()
	if err != nil {
		return nil, fmt.Errorf("ChatGPT Sound requires ChatGPT login — run 'term-llm auth login chatgpt' first: %w", err)
	}
	if creds.IsExpired() {
		if err := refreshChatGPTMusicCreds(creds); err != nil {
			return nil, chatGPTMusicRefreshError(creds, err)
		}
	}
	p := newChatGPTProvider(root, creds, false, nil)
	if len(pc.Headers) > 0 {
		managed := append(providerspec.ManagedHeaders(config.ProviderTypeChatGPT), "ChatGPT-Account-ID", "originator", "User-Agent")
		headers, err := config.ResolveHeaderValues(pc.Headers, managed...)
		if err != nil {
			return nil, fmt.Errorf("providers.%s: %w", name, err)
		}
		p.client = providerhttp.WithHeaders(p.client, root, false, headers)
	}
	return p, nil
}

// IsGeminiProvider reports whether name selects the built-in Gemini provider
// or a configured Gemini account alias.
func IsGeminiProvider(cfg *config.Config, name string) bool {
	if cfg != nil {
		if pc := cfg.GetProviderConfig(name); pc != nil {
			return config.InferProviderType(name, pc.Type) == config.ProviderTypeGemini
		}
	}
	return name == "gemini"
}

// GeminiModel resolves the selected model, defaulting to the short clip rather
// than running a provider's default chat model as a music request.
func GeminiModel(cfg *config.Config, name, override string) string {
	if override = strings.TrimSpace(override); override != "" {
		return strings.TrimPrefix(config.UpstreamModelForProviderModel(cfg, name, override), "models/")
	}
	if cfg == nil {
		return lyriaClip
	}
	if pc := cfg.GetProviderConfig(name); pc != nil && strings.TrimSpace(pc.Model) != "" {
		model := strings.TrimPrefix(config.UpstreamModelForProviderModel(cfg, name, pc.Model), "models/")
		if strings.HasPrefix(model, "lyria-") {
			return model
		}
	}
	return lyriaClip
}

// NewConfiguredGeminiProvider uses the selected Gemini account's endpoint and
// credentials. An explicit alias never falls back to the default account.
func NewConfiguredGeminiProvider(cfg *config.Config, name string) (*GeminiProvider, error) {
	if cfg == nil || !IsGeminiProvider(cfg, name) {
		return nil, fmt.Errorf("provider %q is not configured with type gemini", name)
	}
	if cfg.ProviderDisabled(name) {
		return nil, fmt.Errorf("provider %q is disabled in config", name)
	}
	if err := cfg.ProviderNotEnabledError(name); err != nil {
		return nil, err
	}
	pc := cfg.Providers[name]
	if cfg.ProviderProxyUnavailable(name) {
		return nil, fmt.Errorf("Gemini provider %q has no available credential proxy route", name)
	}
	root, err := config.ResolveBaseURL("providers."+name+".base_url", pc.BaseURL, geminiMusicBaseURL)
	if err != nil {
		return nil, err
	}
	apiKey, err := geminiMusicKey(name, pc)
	if err != nil {
		return nil, err
	}
	p := newGeminiProvider(apiKey, root)
	if _, bound := proxyclient.Lookup(root); !bound && pc.ProxyBinding == "" {
		headers, err := config.ResolveHeaderValues(pc.Headers, providerspec.ManagedHeaders(config.ProviderTypeGemini)...)
		if err != nil {
			return nil, fmt.Errorf("providers.%s: %w", name, err)
		}
		p.client = providerhttp.WithHeaders(p.client, root, false, headers)
	}
	return p, nil
}

func geminiMusicKey(name string, pc config.ProviderConfig) (string, error) {
	path := "providers." + name + ".api_key"
	if pc.ProxyBinding != "" {
		if key := strings.TrimSpace(pc.ResolvedAPIKey); pc.ProxyBinding == pc.BaseURL && key != "" {
			return key, nil
		}
		return "", fmt.Errorf("Gemini provider %q has an invalid credential proxy binding", name)
	}
	customRoot := strings.TrimSpace(pc.BaseURL) != ""
	ref := config.Cred(pc.APIKey)
	if name == "gemini" && !customRoot {
		ref = config.Cred(pc.APIKey, "GEMINI_API_KEY")
	}
	key, err := ref.Resolve()
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	if key == "" {
		if customRoot {
			return "", fmt.Errorf("Gemini music at a custom base_url requires an explicit %s", path)
		}
		if name == "gemini" {
			return "", fmt.Errorf("GEMINI_API_KEY is not set; set it or configure %s", path)
		}
		return "", fmt.Errorf("configure %s to select the intended Gemini account", path)
	}
	return key, nil
}

// NewConfiguredVeniceProvider configures the Venice music API root.
func NewConfiguredVeniceProvider(cfg *config.Config, apiKey string) (*VeniceProvider, error) {
	endpoint, err := cfg.ResolveFeatureEndpoint("venice", "music.venice.base_url", cfg.Music.Venice.BaseURL, veniceBaseURL, cfg.Music.Venice.Headers)
	if err != nil {
		return nil, err
	}
	p := NewVeniceProvider(apiKey)
	p.client = endpoint.Client(p.client)
	p.baseURL = endpoint.BaseURL
	return p, nil
}

// NewConfiguredElevenLabsProvider configures the ElevenLabs music API root.
func NewConfiguredElevenLabsProvider(cfg *config.Config, apiKey string) (*ElevenLabsProvider, error) {
	endpoint, err := cfg.ResolveFeatureEndpoint("elevenlabs", "music.elevenlabs.base_url", cfg.Music.ElevenLabs.BaseURL, elevenLabsBaseURL, cfg.Music.ElevenLabs.Headers)
	if err != nil {
		return nil, err
	}
	p := NewElevenLabsProvider(apiKey)
	p.client = endpoint.Client(p.client)
	p.baseURL = endpoint.BaseURL
	return p, nil
}
