package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/costs"
	"github.com/term-llm/term-llm/internal/app/proxy/exchange"
	"github.com/term-llm/term-llm/internal/app/proxy/forwardhttp"
	"github.com/term-llm/term-llm/internal/app/proxy/grantscope"
	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/app/proxy/routeconfig"
	"github.com/term-llm/term-llm/internal/app/proxy/secretbox"
	"github.com/term-llm/term-llm/internal/fileprivacy"
)

const maxConfig = routeconfig.MaxSize

var slug = providerplan.Slug

type Auth = providerplan.Auth
type HeaderRule = providerplan.HeaderRule
type RouteRule = providerplan.RouteRule
type Route = providerplan.Route
type Provider = providerplan.Provider
type SecretRef = secretbox.Ref
type Config = routeconfig.Config
type MoneySettings = routeconfig.MoneySettings
type MoneyBudget = routeconfig.MoneyBudget
type AccountRef = routeconfig.AccountRef
type material = secretbox.Entry
type activeRoute struct {
	exchange          *exchange.Source
	exchangeHeader    string
	healthFingerprint string
	Route
	target             *url.URL
	origin             string
	authority          string
	legacySRVAuthority string
	headers            http.Header
	rules              []activeRoute // Private destinations; every copy shares the parent authority.
	pathPrefix         string
	credentialHeaders  []string
}
type snapshot struct {
	billingLocation     *time.Location
	exchanges           map[string]*exchange.Source
	config              Config
	revision            int64
	routes              []activeRoute
	secrets             map[string]material
	upstreams           map[string]string // SRV references and their pinned HTTPS destinations.
	stripRequestHeaders forwardhttp.HeaderFilter
}

// Origin normalizes an HTTP(S) upstream origin, including the effective port.
func Origin(raw string) (string, error) { return forwardhttp.Origin(raw) }

var decodeConfig = routeconfig.Decode

func privateFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("cannot open private credential file")
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || fileprivacy.CheckFile(st) != nil || st.Size() > limit {
		return nil, fmt.Errorf("credential file must be a private regular file within size limit")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, fmt.Errorf("cannot read credential file")
	}
	return b, nil
}
func fileConfig(path string) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, fmt.Errorf("cannot open operator configuration")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxConfig+1))
	if err != nil {
		return Config{}, fmt.Errorf("cannot read operator configuration")
	}
	c, err := decodeCurrentConfig(b, false)
	if err == nil {
		// File startup and reload must reject bad rules before bootstrapping accounts.
		_, err = forwardhttp.CompileHeaderFilter(c.StripRequestHeaders)
	}
	return c, err
}
func resolveSecrets(c Config, stored map[string]material, adminFile string, fileMode bool, protected ...string) (map[string]material, error) {
	return secretbox.Resolve(c.Secrets, stored, adminFile, fileMode, protected, slug.MatchString, privateFile, exchange.ValidateSecret)
}
func compile(c Config, revision int64, secrets map[string]material) (*snapshot, error) {
	return compileWithDiscovery(c, revision, secrets, nil)
}

func compileWithDiscovery(c Config, revision int64, secrets map[string]material, previous map[string]string) (*snapshot, error) {
	if err := validateConfigStructure(c); err != nil {
		return nil, err
	}
	billingLocation, err := costs.ValidateMoneySettings(c.Money)
	if err != nil {
		return nil, err
	}
	for _, r := range c.Routes {
		switch r.Billing {
		case "", "unspecified", "pay_as_you_go", "plan", "local":
		default:
			return nil, fmt.Errorf("invalid route billing")
		}
	}
	if c.Routes == nil {
		c.Routes = []Route{}
	} else {
		c.Routes = slices.Clone(c.Routes)
	}
	filter, err := forwardhttp.CompileHeaderFilter(c.StripRequestHeaders)
	if err != nil {
		return nil, err
	}
	c.StripRequestHeaders = append([]string{}, c.StripRequestHeaders...)
	discovery := upstreamDiscovery{previous: previous}
	sources, err := compileExchanges(c, secrets)
	if err != nil {
		return nil, err
	}
	s := &snapshot{config: c, billingLocation: billingLocation, revision: revision, secrets: secrets, stripRequestHeaders: filter, exchanges: sources}
	for i := range s.config.Routes {
		r := &s.config.Routes[i]
		if err := validatePrefix(*r, s.routes); err != nil {
			return nil, err
		}
		r.Relay = c.Providers[r.Provider].Family == relayFamily
		ar, err := compileRoute(r, secrets, &discovery)
		if err != nil {
			return nil, fmt.Errorf("route %s: %w", r.Name, err)
		}
		if err := bindExchange(&ar, s.exchanges); err != nil {
			return nil, fmt.Errorf("route %s: %w", r.Name, err)
		}
		client := c.Providers[r.Provider].Client // static provider headers; route substitutions win
		ar.headers = client.MergeUpstreamHeaders(ar.headers)
		for i := range ar.rules {
			ar.rules[i].headers = client.MergeUpstreamHeaders(ar.rules[i].headers)
		}
		ar.healthFingerprint = routeHealthFingerprint(ar, secrets)
		s.routes = append(s.routes, ar)
	}
	for id, p := range s.config.Providers {
		if p.SpendLimit != nil && !s.spendLimitEligible(id) {
			return nil, fmt.Errorf("provider %s: spend_limit requires pay-as-you-go billing and automatic usage tracking", id)
		}
	}
	s.upstreams = discovery.resolved
	return s, nil
}

func validatePrefix(r Route, routes []activeRoute) error {
	if !safePath(r.LocalPrefix) || r.LocalPrefix == "/" || !strings.HasSuffix(r.LocalPrefix, "/") || strings.Contains(r.LocalPrefix, "%") || strings.Contains(r.LocalPrefix, "//") {
		return fmt.Errorf("route %s needs a canonical non-root prefix ending in /", r.Name)
	}
	for _, reserved := range []string{"/_proxy/", "/healthz/", "/assets/"} {
		if strings.HasPrefix(r.LocalPrefix, reserved) || strings.HasPrefix(reserved, r.LocalPrefix) {
			return fmt.Errorf("route prefix is reserved")
		}
	}
	for _, other := range routes {
		if strings.HasPrefix(r.LocalPrefix, other.LocalPrefix) || strings.HasPrefix(other.LocalPrefix, r.LocalPrefix) {
			return fmt.Errorf("local route prefixes cannot overlap")
		}
	}
	return nil
}

func compileHeaders(r Route, secrets map[string]material) (http.Header, error) {
	for _, rule := range r.SetHeaders {
		if rule.Exchange != "" && !r.Relay {
			return nil, fmt.Errorf("credential exchanges require an HTTPS relay")
		}
		if m, ok := secrets[rule.Secret]; ok && m.Format != "" && m.Format != "text" {
			return nil, fmt.Errorf("signing secrets cannot be sent as headers")
		}
	}
	return forwardhttp.CompileHeaders(r.SetHeaders, r.Enabled, slug.MatchString, func(name string) (string, bool) {
		m, ok := secrets[name]
		return m.Value, ok
	})
}

func routeAuthority(r Route, origin string, u *url.URL) string {
	return routeScope(r).Destination(r.Upstream, origin, u)
}

func routeScope(r Route) grantscope.Scope {
	scope := grantscope.Scope{Account: r.Account, WebSocket: r.WebSocket, Allow: r.Allow, Rules: make([]grantscope.HeaderRule, 0, len(r.SetHeaders))}
	for key, v := range r.SetHeaders {
		scope.Rules = append(scope.Rules, grantscope.HeaderRule{Header: strings.ToLower(key), Secret: v.Secret, Prefix: v.Prefix, Value: v.Value})
	}
	if r.Relay {
		scope.CallerAuthHeader = strings.ToLower(r.CallerAuth.Header)
		scope.CallerAuthPrefix = r.CallerAuth.Prefix
		scope.Redirects = r.Redirects
		scope.ClientValues = grantscope.HeaderNames(r.ClientValues)
	}
	return scope
}
