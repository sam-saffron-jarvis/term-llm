package routeconfig

import (
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/app/proxy/forwardhttp"
	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
)

// Only show validated origins and named references. Paths, header values and
// prefixes can contain credentials and must never appear in a preview.
func destinationChanges(before, after map[string]providerplan.Route, lost []string, resolved map[string]string) []string {
	details := []string{}
	for _, name := range slices.Sorted(maps.Keys(after)) {
		next := after[name]
		old, exists := before[name]
		if exists && reflect.DeepEqual(old, next) {
			continue
		}
		summary := destinations(next, resolved)
		if exists {
			previous := destinations(old, resolved)
			if previous != summary {
				summary = previous + " → " + summary
			}
			if old.Upstream != next.Upstream {
				summary += "; upstream URL changed"
			}
			if old.CallerAuth != next.CallerAuth {
				summary += "; caller authentication changed"
			}
			if !reflect.DeepEqual(old.SetHeaders, next.SetHeaders) {
				summary += "; header bindings changed"
			}
			if !reflect.DeepEqual(old.Rules, next.Rules) {
				summary += "; subpath rules changed"
			}
			if old.Relay != next.Relay {
				summary += "; relay mode changed"
			}
			if !slices.Contains(lost, name) {
				summary += "; approvals kept"
			}
			added := slices.DeleteFunc(slices.Clone(next.ClientValues), func(header string) bool { return slices.Contains(old.ClientValues, header) })
			if len(added) > 0 {
				summary += "; clients blocked until each has a value for " + strings.Join(added, ", ")
			}
		}
		details = append(details, name+": "+summary)
	}
	return details
}

func destinations(r providerplan.Route, resolved map[string]string) string {
	var targets []string
	add := func(raw string, headers map[string]providerplan.HeaderRule) {
		if pinned, ok := resolved[raw]; ok {
			raw = pinned
		}
		// Config has passed compileDestination; never fall back to the raw URL.
		origin, err := forwardhttp.Origin(raw)
		if err != nil {
			origin = "unknown origin"
		}
		var refs []string
		for _, h := range headers {
			switch {
			case h.Secret != "":
				refs = append(refs, "secret: "+h.Secret)
			case h.Exchange != "":
				refs = append(refs, "exchange: "+h.Exchange)
			}
		}
		if r.Account != "" {
			refs = append(refs, "account: "+r.Account)
		}
		if len(refs) > 0 {
			slices.Sort(refs)
			origin += " (" + strings.Join(refs, ", ") + ")"
		}
		targets = append(targets, origin)
	}
	if len(r.Rules) == 0 {
		add(r.Upstream, r.SetHeaders)
	}
	for _, rule := range r.Rules {
		add(rule.Upstream, rule.SetHeaders)
	}
	return strings.Join(targets, ", ")
}
