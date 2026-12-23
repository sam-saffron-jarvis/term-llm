package providerplan

import (
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/term-llm/term-llm/internal/app/proxy/grantscope"
	"github.com/term-llm/term-llm/internal/app/proxy/pathpolicy"
	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/providerspec"
	"github.com/term-llm/term-llm/internal/proxyprofile"
	"golang.org/x/net/http/httpguts"
)

func Group(routes []Route) map[string][]Route {
	out := make(map[string][]Route, len(routes))
	for _, r := range routes {
		out[r.Provider] = append(out[r.Provider], r)
	}
	return out
}

func PrimaryProfile(id string, routes []Route) proxyprofile.Profile {
	var primary proxyprofile.Profile
	for _, r := range routes {
		p, ok := proxyprofile.ByID(r.Profile)
		if !ok {
			continue
		}
		if p.ID == id {
			return p
		}
		if primary.ID == "" || p.Parent == "" {
			primary = p
		}
	}
	return primary
}

func Family(p Provider, primary proxyprofile.Profile) string {
	if primary.ID != "" {
		return primary.Family
	}
	if p.Family != "" {
		return p.Family
	}
	return "inference"
}

// Validate is safe inside the schema migration: no upstream
// discovery, credential reads, or other I/O.
func (c Plan) Validate(defaults map[string]string, secretCount int) error {
	if len(c.Routes) > 128 || secretCount > 256 {
		return fmt.Errorf("at most 128 routes and 256 secret references")
	}
	names := make(map[string]Route, len(c.Routes))
	for _, r := range c.Routes {
		if !Slug.MatchString(r.Name) || names[r.Name].Name != "" {
			return fmt.Errorf("route names must be unique immutable slugs")
		}
		names[r.Name] = r
		if _, ok := c.Providers[r.Provider]; !ok {
			return fmt.Errorf("route %s must name an existing provider", r.Name)
		}
		if _, ok := proxyprofile.ByID(r.Profile); r.Profile != "" && !ok {
			return fmt.Errorf("route %s has an unknown profile", r.Name)
		}
		if err := ValidatePolicy(&r); err != nil {
			return fmt.Errorf("route %s: %w", r.Name, err)
		}
		for _, rule := range r.Rules {
			r.Allow = rule.Allow
			if err := ValidatePolicy(&r); err != nil {
				return fmt.Errorf("route %s rule: %w", r.Name, err)
			}
		}
	}
	groups := Group(c.Routes)
	for id, p := range c.Providers {
		if !Slug.MatchString(id) || len(groups[id]) == 0 {
			return fmt.Errorf("provider %s must have a slug name and at least one route", id)
		}
		if r, ok := names[id]; ok && r.Provider != id {
			return fmt.Errorf("provider %s conflicts with a route owned by %s", id, r.Provider)
		}
		if err := validateProvider(id, p, groups[id]); err != nil {
			return fmt.Errorf("provider %s: %w", id, err)
		}
	}
	for slot, name := range defaults {
		r := names[name]
		p, ok := proxyprofile.ByID(r.Profile)
		if !ok || p.DefaultSelector(r.Provider, slot) == "" {
			return fmt.Errorf("invalid %s default: route %s must serve that slot", slot, name)
		}
	}
	return nil
}

func validateProvider(id string, p Provider, routes []Route) error {
	if limit := p.SpendLimit; limit != nil {
		if limit.Period != "day" && limit.Period != "month" || limit.LimitMicros <= 0 || limit.LimitMicros > pricing.MaxMoneyMicros {
			return fmt.Errorf("spend_limit requires period day or month and a positive USD limit_micros up to %d", pricing.MaxMoneyMicros)
		}
	}
	if p.Family == RelayFamily {
		return validateRelay(p, routes)
	}
	for _, r := range routes {
		if r.ClientValues != nil || r.RateLimitPerMinute != nil {
			return fmt.Errorf("client_values and rate_limit_per_minute require a relay provider")
		}
	}
	primary := PrimaryProfile(id, routes)
	family := Family(p, primary)
	parent := proxyprofile.CanonicalParent(primary.ID)
	if primary.ID != "" && p.Family != "" {
		return fmt.Errorf("family must be omitted when a route has a profile")
	}
	if family == "classification" {
		return validateClassificationProvider(p, primary, routes)
	}
	if primary.EmbedProvider != "" {
		return validateNamedEmbeddingProvider(p, routes)
	}
	inference := 0
	for _, r := range routes {
		profile, profiled := proxyprofile.ByID(r.Profile)
		if profiled && proxyprofile.CanonicalParent(profile.ID) != parent {
			return fmt.Errorf("route %s is outside the %s companion set", r.Name, parent)
		}
		if !profiled || proxyprofile.InferenceCapable(profile) {
			inference++
		}
	}
	builtin, isBuiltin := providerspec.Lookup(id)
	switch family {
	case "search", "media", "embeddings":
		if primary.ID == "" {
			profile, _ := proxyprofile.ByID(id)
			if profile.Family == family {
				parent = proxyprofile.CanonicalParent(profile.ID)
			}
		}
		if id != parent || isBuiltin || p.Client != nil {
			return fmt.Errorf("%s providers must use the canonical name and have no client hints", family)
		}
	case "inference":
		if isBuiltin && (primary.Provider != builtin.Type && (primary.ID != "" || p.Client == nil || p.Client.Type != builtin.Type)) {
			return fmt.Errorf("built-in name requires a primary route serving %s", builtin.Type)
		}
		if id != parent && inference != 1 {
			return fmt.Errorf("named inference providers must own exactly one inference-capable route")
		}
		if p.Client != nil {
			return p.Client.Validate()
		}
	default:
		return fmt.Errorf("unknown family")
	}
	return nil
}

// Classification discovery binds one profiled route per classifier name.
// A profile-less provider is not a classifier, even if its ID now names a preset.
func validateClassificationProvider(p Provider, primary proxyprofile.Profile, routes []Route) error {
	if len(routes) != 1 || primary.ClassifyProvider == "" || p.Client != nil {
		return fmt.Errorf("classification providers must own one classification route and have no client hints")
	}
	if routes[0].WebSocket || len(routes[0].Rules) != 0 {
		return fmt.Errorf("classification routes cannot use WebSocket or subpath rules")
	}
	return nil
}

// Clients select these embeddings providers by name. The only client setting
// is the model, because a stored vector is tied to the model that made it.
func validateNamedEmbeddingProvider(p Provider, routes []Route) error {
	if len(routes) != 1 || routes[0].WebSocket || len(routes[0].Rules) != 0 {
		return fmt.Errorf("named embeddings providers must own one route without WebSocket or subpath rules")
	}
	if p.Client == nil {
		return nil
	}
	rest := *p.Client
	rest.Model = ""
	if !rest.IsZero() {
		return fmt.Errorf("named embeddings providers accept only model in their client config")
	}
	return p.Client.Validate()
}

// SetsModel reports whether the route's model applies to this request, whose
// JSON body names the model. path is relative to the upstream root.
func (r Route) SetsModel(method, path string) bool {
	profile, _ := proxyprofile.ByID(r.Profile)
	return r.Model != "" && method == http.MethodPost && path == profile.ModelPath
}

var modelID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,127}$`)

// ValidatePolicy checks syntax only: account existence and origin scope are
// validated by the trusted account integration before activation/dispatch.
func ValidatePolicy(r *Route) error {
	if r.Account != "" && !Slug.MatchString(r.Account) {
		return fmt.Errorf("invalid account name")
	}
	if r.Redirects != "" && r.Redirects != "passthrough" && r.Redirects != "refuse" {
		return fmt.Errorf("redirects must be passthrough or refuse")
	}
	if r.Usage != "" && r.Usage != "off" && r.Usage != "auto" {
		return fmt.Errorf("usage must be off or auto")
	}
	if r.Model != "" {
		if profile, _ := proxyprofile.ByID(r.Profile); profile.ModelPath == "" {
			return fmt.Errorf("model is only supported on TypeSafe and OpenAI Decisions routes")
		}
		if !modelID.MatchString(r.Model) {
			return fmt.Errorf("model must be a model ID of up to 128 letters, numbers and . _ : / @ -")
		}
	}
	if len(r.Allow) > 128 {
		return fmt.Errorf("at most 128 allow rules")
	}
	seen := map[string]bool{}
	for _, rule := range r.Allow {
		method, p, ok := strings.Cut(rule, " ")
		if r.Account != "" && strings.HasSuffix(p, "/*") && !strings.HasPrefix(p, "=") {
			return fmt.Errorf("catch-all allow rules are not permitted on account routes")
		}
		if !ok || !httpguts.ValidHeaderFieldName(method) || method != strings.ToUpper(method) || method == "CONNECT" ||
			strings.ContainsRune(method, '*') || !pathpolicy.ValidAllowPath(p) || seen[rule] {
			return fmt.Errorf("allow rules must be unique canonical METHOD /prefix, METHOD =/path or METHOD /prefix/* entries")
		}
		seen[rule] = true
	}
	// Rule order has no meaning and must not cause needless regrants.
	r.Allow = append([]string(nil), r.Allow...)
	sort.Strings(r.Allow)
	return nil
}

func validateRelay(p Provider, routes []Route) error {
	if len(routes) != 1 || p.Client != nil {
		return fmt.Errorf("relay providers must own exactly one route and have no client configuration")
	}
	r := routes[0]
	switch {
	case r.Profile != "" || len(r.Rules) != 0 || r.Account != "" || r.WebSocket:
		return fmt.Errorf("relay routes cannot have a profile, subpath rules, an account or WebSocket")
	case r.Usage != "" && r.Usage != "off", r.Billing != "" && r.Billing != "unspecified":
		return fmt.Errorf("relay routes require usage off and unspecified billing")
	case r.AllowHTTP || !strings.HasPrefix(r.Upstream, "https://") || strings.ContainsAny(r.Upstream, "?#"):
		return fmt.Errorf("relay routes require one HTTPS upstream without a query or fragment; allow_insecure_http is not permitted")
	case len(r.Allow) == 0:
		return fmt.Errorf("relay routes require at least one allow entry")
	case r.Redirects != "" && r.Redirects != "refuse":
		return fmt.Errorf("relay routes must refuse redirects")
	case r.RateLimitPerMinute != nil && (*r.RateLimitPerMinute < 1 || *r.RateLimitPerMinute > 100000):
		return fmt.Errorf("rate_limit_per_minute must be between 1 and 100000")
	}
	for _, entry := range r.Allow {
		if strings.HasPrefix(entry, "TRACE ") {
			return fmt.Errorf("TRACE is not allowed on relay routes")
		}
	}
	return grantscope.ValidateSlots(r.ClientValues, r.CallerAuth.Header, maps.Keys(r.SetHeaders))
}
