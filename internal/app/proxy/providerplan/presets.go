package providerplan

import (
	"slices"

	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
	"github.com/term-llm/term-llm/internal/proxyprofile"
)

// Preset only supplies editable creation-time defaults. Forwarding and
// validation remain provider-independent; no credentials or client state live here.
//
// Auth (on the preset or each rule) is the local client authentication format.
// It is also the upstream credential substitution, unless AccountKind names a
// trusted account or Auth is empty (no upstream key).
type Preset struct {
	Rules       []PresetRule `json:"rules,omitempty"`
	ID          string       `json:"id"`
	Label       string       `json:"label"`
	Upstream    string       `json:"upstream"`
	Auth        Auth         `json:"auth"`
	Note        string       `json:"note,omitempty"`
	Billing     string       `json:"billing,omitempty"`
	Usage       string       `json:"usage,omitempty"`
	WebSocket   bool         `json:"websocket,omitempty"`
	AccountKind string       `json:"account_kind,omitempty"`
	Family      string       `json:"family"`
	Allow       []string     `json:"allow,omitempty"`
	// Companions are presets created beside this one so ancillary client
	// features (dictation, embeddings, live) reach their fixed route names.
	// A companion is never offered on its own in the picker.
	Companions []string `json:"companions,omitempty"`
	// NamedEmbedding presets take any provider name and need the model that
	// clients should use, since clients select them as embed.provider.
	NamedEmbedding bool `json:"named_embedding,omitempty"`
	// SetsModel presets let the proxy choose the model for every client.
	SetsModel bool `json:"sets_model,omitempty"`
}

type PresetRule struct {
	PathPrefix string   `json:"path_prefix"`
	Upstream   string   `json:"upstream"`
	Auth       Auth     `json:"auth"`
	Allow      []string `json:"allow,omitempty"`
}

// Notes holds operator guidance that the routing table does not carry.
var Notes = map[string]string{
	"typesafe":          "Runs Jev classification. Use this route's local prefix as the classifier base URL, without adding /v1.",
	"openai-decisions":  "This route serves Decisions only. If needed, set OpenAI organization and project headers on the route.",
	"cloudflare-clef":   "Enter the full Workers AI run root (ending in /ai/run) or AI Gateway Workers AI root (ending in /workers-ai), with the account and gateway IDs filled in. Do not append the model path.",
	"openai-embeddings": "For TEI, vLLM, LiteLLM and other servers with an OpenAI-style /embeddings endpoint. To use it without client configuration, choose it for Embeddings under Client defaults.",
	"openai":            "Set your client's base URL to this route's local prefix, without adding /v1 again.",
	"anthropic":         "The client sends anthropic-version and beta headers unchanged. Put the client token in the client's API key field.",
	"gemini":            "Use a header-based API key, not ?key=. The local route replaces the /v1beta API root.",
	"gemini-live":       "Use a header-based API key, not ?key=.",
	"xai":               "API key access, not a Grok plan login.",
	"chatgpt":           "Only the Codex responses, models, image and realtime-call endpoints are forwarded.",
	"chatgpt-backend":   "Only plan usage and transcription endpoints are forwarded by default. Opt in to Sound audio generation by adding POST /ps/mcp alongside GET /wham/usage and POST /transcribe to the route allowlist.",
	"chatgpt-openai":    "Only embeddings and realtime endpoints are forwarded. How OpenAI bills these for a ChatGPT login is not established, so billing stays unspecified.",
	"grok":              "Only the responses, chat completions, models and billing endpoints are forwarded.",
	"copilot":           "Only the responses, chat completions and models endpoints are forwarded.",
	"claude-bin":        "Use Set up Claude, then sign in normally with term-llm proxy run claude.",
	"agy-bin":           "Personal subscriptions only. Use Antigravity setup, then sign in with term-llm proxy run agy -- acp --login on Linux. The device receives a scoped proxy token, not Google credentials.",
	"bedrock":           "The proxy signs model invoke, converse and OpenAI Responses requests with your AWS keys. Clients use their proxy token, not your keys.",
	"opencode-go":       "One key, one grant, three protocols: Chat Completions and Responses at /, Messages at /messages/, and Gemini at /gemini/. The client still sends its own x-opencode-client and x-opencode-session headers.",
	"elevenlabs":        "The client appends /v1 speech or music paths. Put the client token in its API key field.",
	"ollama":            "Localhost is the proxy machine. Acknowledge HTTP below. No upstream key is substituted; clients still authenticate to the proxy with their client token.",
	"vllm":              "Enter your server URL. Upstream bearer authentication is optional: remove the substitution if the server has no key.",
	"openai-compatible": "Enter your server URL. Upstream bearer authentication is optional: remove the substitution if the server has no key.",
}

type Presets []Preset

func NewPresets(profiles []proxyprofile.Profile, accountKind, native func(string) bool) Presets {
	out := make([]Preset, 0, len(profiles))
	index := make(map[string]int, len(profiles))
	for _, p := range profiles {
		// A gated profile has no verified credentialless path; offering it would
		// claim an integration the proxy cannot deliver. An account kind without
		// proxy custody support cannot be selected either.
		if p.Gate != "" || p.Account != "" && !accountKind(p.Account) {
			continue
		}
		// Keep these profiles readable for existing routes, but do not offer
		// them as presets or provision them alongside a new plan.
		switch p.ID {
		case "grok-bin", "opencode-go-messages", "opencode-go-gemini":
			continue
		}
		preset := Preset{ID: p.ID, Label: p.Label, Upstream: p.Upstream, Auth: Auth{Header: p.Header, Prefix: p.Prefix}, Note: Notes[p.ID], Billing: p.Billing, WebSocket: p.WebSocket, AccountKind: p.Account, Family: p.Family, Allow: slices.Clone(p.Allow), NamedEmbedding: p.EmbedProvider != "", SetsModel: p.ModelPath != ""}
		if p.ID == "opencode-go" {
			preset.Upstream, preset.Auth = "", Auth{}
			preset.Rules = []PresetRule{
				{PathPrefix: "/", Upstream: "https://opencode.ai/zen/go/v1", Auth: Auth{Header: "Authorization", Prefix: "Bearer "}},
				{PathPrefix: "/messages/", Upstream: "https://opencode.ai/zen/go", Auth: Auth{Header: "x-api-key"}},
				{PathPrefix: "/gemini/", Upstream: "https://opencode.ai/inference/go/v1", Auth: Auth{Header: "x-goog-api-key"}},
			}
		}
		if len(preset.Rules) != 0 {
			for i := range preset.Rules {
				preset.Rules[i].Allow = slices.Clone(preset.Allow)
			}
			preset.Allow = nil
		}
		if p.Billing == "local" {
			preset.Auth = Auth{} // Default bearer client authentication, no upstream key.
		}
		if proxyprofile.InferenceCapable(p) || usagetap.IsExaRoot(p.Upstream) || p.ID == "typesafe" {
			preset.Usage = "auto"
		} else if p.ClassifyProvider != "" {
			preset.Usage = "off"
		}
		if p.Account != "" && p.Account != "aws-sigv4" && !native(p.Account) {
			preset.Note = joinNote("Uses a trusted "+p.Account+" account held by the proxy; choose it below. No API key is stored on the route.", preset.Note)
		}
		if p.WebSocket {
			preset.Note = joinNote(preset.Note, "WebSocket upgrades are forwarded for this route.")
		}
		if p.PathSuffix != "" {
			preset.Note = joinNote(preset.Note, "Full-endpoint clients append "+p.PathSuffix+" to the route URL.")
		}
		index[p.ID] = len(out)
		out = append(out, preset)
	}
	for _, p := range profiles {
		parent, parentOffered := index[p.Parent]
		_, childOffered := index[p.ID]
		if parentOffered && childOffered {
			out[parent].Companions = append(out[parent].Companions, p.ID)
		}
	}
	return out
}

func (presets Presets) Find(id string) (Preset, bool) {
	for _, preset := range presets {
		if preset.ID == id {
			return preset, true
		}
	}
	return Preset{}, false
}

func providerPresetCompanions(p Preset) []string {
	return append([]string{p.ID}, p.Companions...)
}

func (p Preset) NewRoute(provider, name, secret string) Route {
	r := Route{Name: name, Provider: provider, Profile: p.ID, Enabled: true,
		LocalPrefix: "/" + name + "/", Upstream: p.Upstream, CallerAuth: p.Auth,
		WebSocket: p.WebSocket, Allow: slices.Clone(p.Allow), Billing: p.Billing, Usage: p.Usage}
	r.SetHeaders = presetHeaders(p.Auth, secret)
	for _, child := range p.Rules {
		r.Rules = append(r.Rules, RouteRule{PathPrefix: child.PathPrefix, Upstream: child.Upstream,
			CallerAuth: child.Auth, SetHeaders: presetHeaders(child.Auth, secret), Allow: slices.Clone(child.Allow)})
	}
	return r
}

func presetHeaders(auth Auth, secret string) map[string]HeaderRule {
	if secret == "" || auth.Header == "" {
		return nil
	}
	return map[string]HeaderRule{auth.Header: {Secret: secret, Prefix: auth.Prefix}}
}

func joinNote(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + " " + b
}
