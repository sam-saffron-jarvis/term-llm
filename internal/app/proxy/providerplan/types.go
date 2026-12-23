// Package providerplan builds and validates candidate proxy provider routes without activating them.
package providerplan

import (
	"regexp"

	"github.com/term-llm/term-llm/internal/app/proxy/forwardhttp"
	"github.com/term-llm/term-llm/internal/proxyprofile"
)

const RelayFamily = "relay"

var Slug = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

type Auth struct {
	Header string `json:"header" yaml:"header"`
	Prefix string `json:"prefix" yaml:"prefix,omitempty"`
}
type HeaderRule = forwardhttp.HeaderRule

// RouteRule maps a canonical subpath of the parent mount to one fixed upstream.
// Caller authentication and allow policies apply only to the selected rule.
type RouteRule struct {
	PathPrefix string                `json:"path_prefix" yaml:"path_prefix"`
	Upstream   string                `json:"upstream" yaml:"upstream"`
	CallerAuth Auth                  `json:"caller_auth" yaml:"caller_auth"`
	SetHeaders map[string]HeaderRule `json:"set_headers" yaml:"set_headers"`
	Allow      []string              `json:"allow,omitempty" yaml:"allow,omitempty"`
}

type Route struct {
	ClientValues       []string              `json:"client_values,omitempty" yaml:"client_values,omitempty"`
	RateLimitPerMinute *int                  `json:"rate_limit_per_minute,omitempty" yaml:"rate_limit_per_minute,omitempty"`
	Relay              bool                  `json:"-" yaml:"-"` // Derived during compilation, never accepted from configuration.
	Rules              []RouteRule           `json:"rules,omitempty" yaml:"rules,omitempty"`
	Billing            string                `json:"billing,omitempty" yaml:"billing,omitempty"`
	Account            string                `json:"account,omitempty" yaml:"account,omitempty"`
	WebSocket          bool                  `json:"websocket,omitempty" yaml:"websocket,omitempty"`
	Allow              []string              `json:"allow,omitempty" yaml:"allow,omitempty"`
	Redirects          string                `json:"redirects,omitempty" yaml:"redirects,omitempty"`
	Usage              string                `json:"usage,omitempty" yaml:"usage,omitempty"`
	Name               string                `json:"name" yaml:"name"`
	Provider           string                `json:"provider" yaml:"provider"`
	Profile            string                `json:"profile,omitempty" yaml:"profile,omitempty"`
	LocalPrefix        string                `json:"local_prefix" yaml:"local_prefix"`
	Upstream           string                `json:"upstream" yaml:"upstream"`
	Model              string                `json:"model,omitempty" yaml:"model,omitempty"` // Replaces or fills in the model clients send.
	Enabled            bool                  `json:"enabled" yaml:"enabled"`
	AllowHTTP          bool                  `json:"allow_insecure_http" yaml:"allow_insecure_http,omitempty"`
	CallerAuth         Auth                  `json:"caller_auth" yaml:"caller_auth"`
	SetHeaders         map[string]HeaderRule `json:"set_headers" yaml:"set_headers"`
	RequestIDHeader    string                `json:"request_id_header,omitempty" yaml:"request_id_header,omitempty"`
}

// SpendLimit is a provider-wide admission limit in millionths of a US dollar.
type SpendLimit struct {
	Period      string `json:"period" yaml:"period"`
	LimitMicros int64  `json:"limit_micros" yaml:"limit_micros"`
}

type Provider struct {
	SpendLimit *SpendLimit                        `json:"spend_limit,omitempty" yaml:"spend_limit,omitempty"`
	Label      string                             `json:"label" yaml:"label"`
	Family     string                             `json:"family,omitempty" yaml:"family,omitempty"`
	Client     *proxyprofile.ClientProviderConfig `json:"client,omitempty" yaml:"client,omitempty"`
}

// Plan contains only the parts of configuration changed by adding a provider.
type Plan struct {
	Routes    []Route
	Providers map[string]Provider
}
