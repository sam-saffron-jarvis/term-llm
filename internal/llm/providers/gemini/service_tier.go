package gemini

import (
	"net/http"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

const (
	serviceTierFlex = "flex"

	// Google may queue a Flex request for 15 minutes. flexServerTimeout, in
	// seconds, asks it not to give up sooner: its default is 10 minutes. The
	// client waits a little longer still, so that Google's own error arrives.
	flexServerTimeout = "900"
	flexStartTimeout  = 16 * time.Minute
)

// requestServiceTier returns the tier to send, or "" for Google's default. A
// tier set on the request replaces the configured one, even if it's empty.
func (p *Provider) requestServiceTier(req core.Request) string {
	if p.fixedRequestConfig {
		return "" // These are Google's tiers, not the gateway's.
	}
	tier := p.serviceTier
	if req.ServiceTierSet || strings.TrimSpace(req.ServiceTier) != "" {
		tier = req.ServiceTier
	}
	switch tier = strings.ToLower(core.NormalizeServiceTier(tier)); tier {
	case "auto", "default": // OpenAI's names for no particular tier.
		return ""
	default:
		return tier
	}
}

// withStartTimeout returns a copy of client that waits this long for a response
// to start. A custom RoundTripper keeps its own limits.
func withStartTimeout(client *http.Client, timeout time.Duration) *http.Client {
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		return client
	}
	transport = transport.Clone()
	transport.ResponseHeaderTimeout = timeout
	patient := *client
	patient.Transport = transport
	return &patient
}
