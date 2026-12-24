package bedrock

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/awsauth"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/anthropic"
	"github.com/term-llm/term-llm/internal/llm/providers/responses"
)

// Provider implements Provider using AWS Bedrock. Claude requests go through an
// embedded AnthropicProvider, only differing in client creation (AWS credentials
// instead of API key). OpenAI models go through the Responses API.
type Provider struct {
	inner     *anthropic.AnthropicProvider
	responses *responses.ResponsesClient
	model     string // configured model name, before resolution
	resolveID func(string) string
	region    string // resolved AWS region for display
}

// bedrockBaseModelMap maps friendly model names to Bedrock model IDs without
// a geographic prefix. The prefix (us., eu., ap.) is derived from the
// configured region at provider creation time.
var bedrockBaseModelMap = map[string]string{
	// Current generation
	"claude-opus-4-7":   "anthropic.claude-opus-4-7",
	"claude-opus-4-6":   "anthropic.claude-opus-4-6-v1",
	"claude-sonnet-4-6": "anthropic.claude-sonnet-4-6",
	"claude-haiku-4-5":  "anthropic.claude-haiku-4-5-20251001-v1:0",
	// Previous generation
	"claude-sonnet-4-5": "anthropic.claude-sonnet-4-5-20250929-v1:0",
	"claude-opus-4-5":   "anthropic.claude-opus-4-5-20251101-v1:0",
	"claude-sonnet-4":   "anthropic.claude-sonnet-4-20250514-v1:0",
}

// bedrockGeoPrefix returns the cross-region inference prefix for the given
// AWS region. This determines data residency for cross-region inference.
func bedrockGeoPrefix(region string) string {
	switch {
	case strings.HasPrefix(region, "eu-"):
		return "eu"
	case strings.HasPrefix(region, "ap-"):
		return "ap"
	default:
		return "us"
	}
}

// resolveBedrockModelID translates a friendly model name to a Bedrock model ID.
// Resolution order: userMap (config) -> built-in map with geo prefix -> passthrough.
// The model should already have -thinking/-1m suffixes stripped.
func resolveBedrockModelID(model string, userMap map[string]string, region string) string {
	// 1. User-defined model_map from config
	if userMap != nil {
		if id, ok := userMap[model]; ok {
			return id
		}
	}

	// 2. Built-in translation table with geography-appropriate prefix
	if base, ok := bedrockBaseModelMap[model]; ok {
		return bedrockGeoPrefix(region) + "." + base
	}

	// 3. Passthrough
	return model
}

// isQualifiedBedrockID returns true if the model string is already a
// fully-qualified Bedrock model ID or ARN that should not be translated.
func isQualifiedBedrockID(model string) bool {
	for _, prefix := range []string{
		"anthropic.",
		"us.anthropic.",
		"eu.anthropic.",
		"ap.anthropic.",
		"global.anthropic.",
		"arn:aws:bedrock:",
	} {
		if strings.HasPrefix(model, prefix) {
			return true
		}
	}
	return false
}

// resolveBedrockAuth resolves the region and SigV4 credential chain. With a
// Bedrock API key (AWS_BEARER_TOKEN_BEDROCK) the credential chain is unused,
// so a broken shared profile must not prevent provider creation; the region
// then falls back to config and environment.
func resolveBedrockAuth(region, profile, accessKey, secretKey, sessionToken, bearerToken string) (string, awsauth.CredentialsProvider, error) {
	resolved, err := awsauth.Resolve(context.Background(), awsauth.Options{
		Region:          region,
		Profile:         profile,
		AccessKeyID:     accessKey,
		SecretAccessKey: secretKey,
		SessionToken:    sessionToken,
	})
	var resolvedRegion string
	var credentials awsauth.CredentialsProvider
	switch {
	case err == nil:
		resolvedRegion, credentials = resolved.Region, resolved.Credentials
	case bearerToken != "":
		resolvedRegion = firstNonEmpty(region, os.Getenv("AWS_REGION"), os.Getenv("AWS_DEFAULT_REGION"))
	default:
		return "", nil, fmt.Errorf("failed to load AWS config: %w", err)
	}
	// Apply region fallback so the Bedrock client actually uses it
	if resolvedRegion == "" {
		resolvedRegion = "us-east-1"
	}
	return resolvedRegion, credentials, nil
}

// New creates a new AWS Bedrock provider for Claude and OpenAI models.
// headers are extra HTTP headers; anthropic-beta values are moved into the
// request body as Bedrock requires, and the rest are SigV4-signed.
func New(model, region, profile, accessKey, secretKey, sessionToken string, modelMap, headers map[string]string) (*Provider, error) {
	return NewWithBaseURL(model, region, profile, accessKey, secretKey, sessionToken, modelMap, headers, "")
}

// NewWithBaseURL configures a custom Bedrock runtime API root.
func NewWithBaseURL(model, region, profile, accessKey, secretKey, sessionToken string, modelMap, headers map[string]string, baseURL string) (*Provider, error) {
	extraHeaders, err := anthropic.NewExtraHeaders(headers)
	if err != nil {
		return nil, err
	}
	resolvedRegion, credentials, bearerToken, err := resolveEndpointAuth(baseURL, region, profile, accessKey, secretKey, sessionToken)
	if err != nil {
		return nil, err
	}

	// Friendly names resolve through model_map, then the built-in table with
	// a geographic prefix from the resolved region; qualified IDs/ARNs pass
	// through. The same resolver decodes per-request models, so the engine's
	// request model (the configured friendly name) never reaches Bedrock.
	resolveID := func(name string) string {
		if isQualifiedBedrockID(name) {
			return name
		}
		return resolveBedrockModelID(name, modelMap, resolvedRegion)
	}
	transport := &bedrockTransport{
		region:      resolvedRegion,
		baseURL:     strings.TrimRight(baseURL, "/"),
		credentials: credentials,
		bearerToken: bearerToken,
		now:         time.Now,
	}
	responsesClient, err := newResponsesClient(transport, headers)
	if err != nil {
		return nil, err
	}

	return &Provider{
		inner:     anthropic.NewTransportProvider(model, extraHeaders, transport, resolveID),
		responses: responsesClient,
		model:     model,
		resolveID: resolveID,
		region:    resolvedRegion,
	}, nil
}

func (p *Provider) Name() string {
	if id, effort, ok := p.openAIModel(p.model); ok {
		if effort != "" {
			return fmt.Sprintf("Bedrock (%s, effort=%s, %s)", id, effort, p.region)
		}
		return fmt.Sprintf("Bedrock (%s, %s)", id, p.region)
	}
	d := p.inner.Details()
	model := d.Model
	suffix := ""
	if d.Use1M {
		suffix = ", 1m"
	}
	if d.Adaptive {
		return fmt.Sprintf("Bedrock (%s, adaptive%s, %s)", model, suffix, p.region)
	}
	if d.ThinkingBudget > 0 {
		return fmt.Sprintf("Bedrock (%s, thinking=%dk%s, %s)", model, d.ThinkingBudget/1000, suffix, p.region)
	}
	if d.Use1M {
		return fmt.Sprintf("Bedrock (%s, 1m, %s)", model, p.region)
	}
	return fmt.Sprintf("Bedrock (%s, %s)", model, p.region)
}

func (p *Provider) Credential() string {
	return "aws"
}

func (p *Provider) Capabilities() core.Capabilities {
	// AWS's hosted search for OpenAI models needs its own permissions and is
	// billed separately, so they use term-llm's search tools.
	_, _, openAI := p.openAIModel(p.model)
	return core.Capabilities{
		NativeWebSearch:    !openAI,
		NativeWebFetch:     !openAI,
		ToolCalls:          true,
		SupportsToolChoice: true,
	}
}

func (p *Provider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	id, effort, openAI := p.openAIModel(core.ChooseModel(req.Model, p.model))
	req.Messages = withoutForeignReasoning(req.Messages, openAI)
	if openAI {
		return p.streamResponses(ctx, req, id, effort)
	}
	return p.inner.Stream(ctx, req)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
