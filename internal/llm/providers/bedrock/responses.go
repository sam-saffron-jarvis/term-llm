package bedrock

import (
	"bytes"
	"context"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/buildinfo"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/anthropic"
	"github.com/term-llm/term-llm/internal/llm/providers/responses"
	"github.com/term-llm/term-llm/internal/providerhttp"
)

// openAIModelID matches OpenAI models on Bedrock. They use OpenAI's Responses
// API instead of the Messages format Claude uses. An application inference
// profile ARN doesn't name its model, and AWS rejects those on the Responses
// API anyway.
var openAIModelID = regexp.MustCompile(`^(?:[a-z-]+\.)?openai\.(.+)$`)

// OpenAIModelName returns a Bedrock model's name on OpenAI's own API, such as
// gpt-6-luna for global.openai.gpt-6-luna. ok is false for other models.
func OpenAIModelName(id string) (name string, ok bool) {
	if match := openAIModelID.FindStringSubmatch(id); match != nil {
		return match[1], true
	}
	return "", false
}

// openAIEfforts are the effort suffixes accepted on OpenAI model names.
var openAIEfforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// maxPromptCacheKeyLength is OpenAI's limit for prompt_cache_key.
const maxPromptCacheKeyLength = 64

// openAIModel resolves name to an OpenAI model ID and the effort in its suffix,
// as in luna-high. An alias wins over a suffix, so it may itself end in an
// effort. ok is false for every other model.
func (p *Provider) openAIModel(name string) (id, effort string, ok bool) {
	name = strings.TrimSpace(name)
	id = p.resolveID(name)
	if _, ok = OpenAIModelName(id); ok && id != name {
		return id, "", true
	}
	if i := strings.LastIndexByte(name, '-'); i > 0 && slices.Contains(openAIEfforts, name[i+1:]) {
		id, effort = p.resolveID(name[:i]), name[i+1:]
	}
	if _, ok = OpenAIModelName(id); !ok {
		return "", "", false
	}
	return id, effort, true
}

// newResponsesClient builds the client for OpenAI models. It shares Claude's
// endpoint and credentials.
func newResponsesClient(t *bedrockTransport, headers map[string]string) (*responses.ResponsesClient, error) {
	client := &responses.ResponsesClient{
		BaseURL:            t.responsesURL(),
		HTTPClient:         anthropic.NewHTTPClient(),
		ExtraHeaders:       map[string]string{"User-Agent": buildinfo.UserAgent()},
		DisableServerState: true,
		// Report refusals as Claude models do. The default message blames the
		// token and drops the reason when it isn't JSON.
		HandleError: func(resp *http.Response, body []byte) error {
			return providerhttp.NewStatusError("bedrock", resp, body)
		},
	}
	if t.bearerToken != "" {
		client.GetAuthHeader = func() string { return "Bearer " + t.bearerToken }
	} else {
		client.HTTPClient.Transport = signingTransport{next: client.HTTPClient.Transport, auth: t}
	}
	headers = maps.Clone(headers)
	maps.DeleteFunc(headers, func(name, _ string) bool {
		return strings.EqualFold(strings.TrimSpace(name), "anthropic-beta")
	})
	return client, client.SetConfiguredHeaders(headers)
}

// signingTransport signs each request as it is sent, so the signature covers
// configured headers.
type signingTransport struct {
	next http.RoundTripper
	auth *bedrockTransport
}

func (s signingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	req.Body.Close()
	if err != nil {
		return nil, err
	}
	signed := req.Clone(req.Context())
	signed.Body = io.NopCloser(bytes.NewReader(body))
	if err := s.auth.authorize(req.Context(), signed, body); err != nil {
		return nil, err
	}
	return s.next.RoundTrip(signed)
}

func (p *Provider) streamResponses(ctx context.Context, req core.Request, model, effort string) (core.Stream, error) {
	_, configured, _ := p.openAIModel(p.model)
	effort = firstNonEmpty(strings.TrimSpace(req.ReasoningEffort), effort, configured)
	tools := responses.BuildResponsesTools(req.Tools)
	store := false // AWS otherwise keeps the exchange for 30 days.
	request := responses.ResponsesRequest{
		Model:            model,
		Messages:         req.Messages,
		Tools:            tools,
		Include:          []string{"reasoning.encrypted_content"},
		Store:            &store,
		Stream:           true,
		Reasoning:        &responses.ResponsesReasoning{Effort: effort, Summary: "auto"},
		FileUploadPolicy: openAIFilePolicy(),
	}
	if len(req.SessionID) <= maxPromptCacheKeyLength {
		request.PromptCacheKey = req.SessionID
	}
	if req.ToolChoice.Mode != "" {
		request.ToolChoice = responses.BuildResponsesToolChoice(req.ToolChoice)
	}
	if len(tools) > 0 {
		request.ParallelToolCalls = &req.ParallelToolCalls
	}
	if req.MaxOutputTokens > 0 {
		request.MaxOutputTokens = anthropic.ClampOutputTokens(req.MaxOutputTokens, model)
	}
	if req.TemperatureSet || req.Temperature != 0 {
		value := float64(req.Temperature)
		request.Temperature = &value
	}
	if req.TopPSet || req.TopP != 0 {
		value := float64(req.TopP)
		request.TopP = &value
	}
	stream, err := p.responses.Stream(ctx, request, req.DebugRaw)
	// Aliases such as model_map names mean nothing to a price catalog.
	if err == nil && !strings.HasPrefix(model, "arn:") {
		stream = core.StreamWithUsage(stream, func(u *core.Usage) { u.Billing.PriceModel = "amazon-bedrock/" + model })
	}
	return core.StreamWithModelSelection(stream, core.ModelSelection{Model: model, Effort: effort}, err)
}

// openAIFilePolicy follows OpenAI's upload rules but sends only PDFs as files.
// Other document types are untested on Bedrock.
func openAIFilePolicy() responses.FileUploadPolicy {
	var policy responses.FileUploadPolicy
	if defaults := responses.ParentHooks.DefaultFileUploadPolicy; defaults != nil {
		policy = defaults()
	}
	policy.NativeMimeTypes = []string{"application/pdf"}
	return policy
}

// withoutForeignReasoning drops reasoning written by the other model family.
// Each API rejects a request that replays the other's, which would break
// switching between Claude and OpenAI models in one session. Only reasoning
// from the Responses API has an item ID.
func withoutForeignReasoning(messages []core.Message, openAI bool) []core.Message {
	foreign := func(part core.Part) bool {
		return part.ReasoningEncryptedContent != "" && (part.ReasoningItemID != "") != openAI
	}
	out := slices.Clone(messages)
	for i := range out {
		if !slices.ContainsFunc(out[i].Parts, foreign) {
			continue
		}
		out[i].Parts = slices.Clone(out[i].Parts)
		for j, part := range out[i].Parts {
			if foreign(part) {
				out[i].Parts[j].ReasoningEncryptedContent = ""
			}
		}
	}
	return out
}
