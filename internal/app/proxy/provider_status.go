package proxy

import (
	"maps"
	"net/http"
	"slices"

	"github.com/term-llm/term-llm/internal/app/proxy/providercheck"
	"github.com/term-llm/term-llm/internal/app/proxy/providerhealth"
	"github.com/term-llm/term-llm/internal/proxyprofile"
)

func providerStatus(id string, routes []activeRoute, accounts map[string]AccountInfo, secrets map[string]material) (string, string) {
	sum := providerhealth.Evaluate(nil, providerRouteSpecs(id, routes, secrets, accounts, nil), accountStatesMap(accounts))
	return sum.Status, sum.Reason
}

func accountStatesMap(accounts map[string]AccountInfo) map[string]providerhealth.AccountState {
	out := make(map[string]providerhealth.AccountState, len(accounts))
	for name, a := range accounts {
		out[name] = providerhealth.AccountState{State: a.State, AuthMode: a.AuthMode, ExpiresAt: a.ExpiresAt, MigrationNeeded: nativeProviderForKind(a.Kind) != nil && a.AuthMode != claudeSharedMode}
	}
	return out
}

func routeHealthFingerprint(r activeRoute, secrets map[string]material) string {
	dests := r.destinations()
	specs := make([]providerhealth.DestinationSpec, 0, len(dests))
	for _, d := range dests {
		rules := make(map[string]providerhealth.HeaderRuleSpec, len(d.SetHeaders))
		for k, rule := range d.SetHeaders {
			_, has := secrets[rule.Secret]
			var exchFP string
			if rule.Exchange != "" && d.exchange != nil {
				exchFP = d.exchange.HealthFingerprint()
			}
			rules[k] = providerhealth.HeaderRuleSpec{Exchange: rule.Exchange, ExchangeFingerprint: exchFP, Secret: rule.Secret, Prefix: rule.Prefix, Value: rule.Value, HasSecret: rule.Secret == "" || has}
		}
		targetURL := ""
		if d.target != nil {
			targetURL = d.target.String()
		}
		specs = append(specs, providerhealth.DestinationSpec{PathPrefix: d.pathPrefix, Upstream: d.Upstream, TargetURL: targetURL, Allow: d.Allow, SetHeaders: rules, Headers: d.headers})
	}
	return providerhealth.RouteFingerprint(providerhealth.RouteFingerprintInput{Provider: r.Provider, Profile: r.Profile, Account: r.Account, Redirects: r.Redirects, Model: r.Model, WebSocket: r.WebSocket, Allow: r.Allow, ClientValues: r.ClientValues, Destinations: specs})
}

func accountHealthIdentity(a accountRecord) string {
	return providerhealth.AccountIdentity(a.Name, a.Kind, a.AuthMode, a.identityVersion, a.operator.Region, a.endpoint, a.claudeSharedID, a.credentials.AccountID)
}

func providerRouteSpecs(id string, routes []activeRoute, secrets map[string]material, accounts map[string]AccountInfo, identities map[string]string) []providerhealth.RouteSpec {
	var out []providerhealth.RouteSpec
	for _, r := range routes {
		if r.Provider != id {
			continue
		}
		var missingSecret, insecure bool
		var exchangeErr string
		for _, dest := range r.destinations() {
			for _, rule := range dest.SetHeaders {
				if _, ok := secrets[rule.Secret]; rule.Secret != "" && !ok {
					missingSecret = true
				}
			}
			if dest.exchange != nil && exchangeErr == "" {
				exchangeErr = dest.exchange.Status().LastError
			}
			insecure = insecure || (dest.target != nil && providerhealth.UnencryptedUpstream(dest.target.Scheme, dest.target.Hostname()))
		}
		fp := r.healthFingerprint
		out = append(out, providerhealth.RouteSpec{Name: r.Name, Enabled: r.Enabled, Account: r.Account, MissingSecret: missingSecret, ExchangeError: exchangeErr, InsecureHTTP: insecure, RouteFingerprint: fp, IdentityKey: providerhealth.IdentityKey(fp, identities[r.Account]), AccountGeneration: accounts[r.Account].Generation})
	}
	return out
}

func (s *Service) reconcileHealthLocked() {
	if s.health == nil || s.snap == nil {
		return
	}
	fps := make(map[string]string, len(s.snap.routes))
	for _, r := range s.snap.routes {
		fps[r.Name] = r.healthFingerprint
	}
	s.health.Reconcile(fps)
}

func (s *Service) resolveLiveHealthRoute(snap *snapshot, routeName string, custody *accountTransport, requireReady bool) (string, string, int64, bool) {
	if s == nil || s.health == nil || snap == nil || routeName == "" {
		return "", "", 0, false
	}
	oldRoute := snap.routeByName(routeName)
	if oldRoute == nil || !oldRoute.Enabled {
		return "", "", 0, false
	}
	s.mu.RLock()
	curSnap := s.snap
	s.mu.RUnlock()
	if curSnap == nil {
		return "", "", 0, false
	}
	curRoute := curSnap.routeByName(routeName)
	if curRoute == nil || !curRoute.Enabled {
		return "", "", 0, false
	}
	curFP := curRoute.healthFingerprint
	if oldRoute.healthFingerprint != curFP {
		return "", "", 0, false
	}
	if curRoute.Account == "" {
		return curFP, curFP, 0, true
	}
	a, err := s.store.account(curRoute.Account)
	if err != nil || (custody != nil && custody.dispatched && a.identityVersion != custody.identityVersion) || (requireReady && a.State != "ready") {
		return "", "", 0, false
	}
	return curFP, providerhealth.IdentityKey(curFP, accountHealthIdentity(a)), a.Generation, true
}

func (r activeRoute) usesProviderCredential() bool {
	if len(r.ClientValues) > 0 {
		return false
	}
	if r.Account != "" || r.exchange != nil {
		return true
	}
	for _, rule := range r.SetHeaders {
		if rule.Secret != "" || rule.Exchange != "" {
			return true
		}
	}
	return false
}

func (s *Service) recordDispatchHealth(snap *snapshot, ar activeRoute, custody *accountTransport, rec *Record, upstreamAuth string, refusedRedirect bool, transportErr error) {
	if rec == nil || rec.Method == http.MethodOptions || rec.Method == http.MethodHead {
		return
	}
	// OpenRouter serves public catalog requests even when a key is invalid.
	if ar.Profile == "openrouter" && rec.Method == http.MethodGet && rec.Path != "/key" {
		return
	}
	// On an inference route a refused read (usually a catalog such as GET
	// /models that a compatible gateway denies or omits) describes that
	// resource, not the provider. Inference requests decide whether it works.
	if rec.Method == http.MethodGet && rec.Status >= 400 && rec.Status < 500 && rec.Status != http.StatusTooManyRequests && !ar.Relay && inferenceProfiles[ar.Profile] {
		return
	}
	if (rec.Status == http.StatusUnauthorized || rec.Status == http.StatusForbidden) && !ar.usesProviderCredential() {
		return
	}
	if fp, key, gen, ok := s.resolveLiveHealthRoute(snap, ar.Name, custody, false); ok {
		s.health.RecordDispatch(ar.Name, fp, key, gen, providerhealth.DispatchObservation{Status: rec.Status, Outcome: rec.Outcome, UpstreamAuth: upstreamAuth, RefusedRedirect: refusedRedirect, TransportErr: transportErr, Usage: rec.Usage, ResponseMeta: rec.ResponseMeta})
	}
}

// inferenceProfiles is built once so the dispatch path never rebuilds the profile table.
var inferenceProfiles = func() map[string]bool {
	ids := map[string]bool{}
	for _, p := range proxyprofile.All() {
		if p.Family == "inference" {
			ids[p.ID] = true
		}
	}
	return ids
}()

func (s *Service) recordWebSocketTurnHealth(snap *snapshot, routeName string, custody *accountTransport, rec Record) {
	if fp, key, _, ok := s.resolveLiveHealthRoute(snap, routeName, custody, false); ok {
		s.health.RecordWebSocketTurn(routeName, fp, key, providerhealth.TurnObservation{Outcome: rec.Outcome, Usage: rec.Usage, ResponseMeta: rec.ResponseMeta})
	}
}

// recordProviderTest records a saved provider check when its route and credentials still match active config.
func (s *Service) recordProviderTest(snap *snapshot, custody *accountTransport, result providercheck.Result) {
	routeName := result.Route
	if result.Local || routeName == "" {
		return
	}
	if fp, key, gen, ok := s.resolveLiveHealthRoute(snap, routeName, custody, result.OK); ok {
		s.health.RecordTest(routeName, fp, key, gen, result)
	}
}

type adminRouteInfo struct {
	Route
	Profile string   `json:"profile"`
	Serves  []string `json:"serves"`
}

func routeServes(r Route, family string) []string {
	p, _ := proxyprofile.ByID(r.Profile)
	keys := map[string]bool{}
	if family == "inference" && (p.ID == "" || proxyprofile.InferenceCapable(p)) {
		name := r.Provider
		if r.Provider == proxyprofile.CanonicalParent(p.ID) && p.Provider != "" {
			name = string(p.Provider)
		}
		keys["providers."+name+".base_url"] = true
		keys["providers."+name+".api_key"] = true
	}
	if selector := p.DefaultSelector(r.Provider, "classify"); selector != "" {
		root := "classify.providers." + selector
		keys[root+".base_url"] = true
		keys[root+".api_key"] = true
		keys["classify: "+selector] = true
	} else if p.EmbedProvider != "" {
		keys["embed: "+r.Provider] = true
	} else if r.Provider == proxyprofile.CanonicalParent(p.ID) {
		for _, b := range p.Bindings {
			if b.Root != "" {
				keys[b.Root] = true
			}
			if b.Key != "" {
				keys[b.Key] = true
			}
		}
		for slot, selector := range p.Slots {
			keys[slot+": "+selector] = true
		}
	}
	return slices.Sorted(maps.Keys(keys))
}

type adminProviderInfo struct {
	SpendLimitEligible bool                               `json:"spend_limit_eligible,omitempty"`
	SpendLimit         *spendStatus                       `json:"spend_limit,omitempty"`
	ID                 string                             `json:"id"`
	Label              string                             `json:"label"`
	Family             string                             `json:"family"`
	Routes             []string                           `json:"routes"`
	Config             *proxyprofile.ClientProviderConfig `json:"config,omitempty"`
	ConfigYAML         string                             `json:"config_yaml,omitempty"`
	Testable           bool                               `json:"testable,omitempty"`
	providerhealth.Summary
}

func (s *snapshot) adminProviders(accounts []AccountInfo) ([]adminProviderInfo, []adminRouteInfo) {
	return s.adminProvidersWithHealth(accounts, nil, nil)
}

func (s *snapshot) adminProvidersWithHealth(accounts []AccountInfo, identities map[string]string, health *providerhealth.Tracker) ([]adminProviderInfo, []adminRouteInfo) {
	groups := providerRoutes(s.config)
	infos := make([]adminProviderInfo, 0, len(groups))
	byName := accountsByName(accounts)
	accountStates := accountStatesMap(byName)
	families := make(map[string]string, len(groups))
	for _, id := range slices.Sorted(maps.Keys(s.config.Providers)) {
		p := s.config.Providers[id]
		family := providerFamily(p, primaryProfile(id, groups[id]))
		families[id] = family
		sum := providerhealth.Evaluate(health, providerRouteSpecs(id, s.routes, s.secrets, byName, identities), accountStates)
		info := adminProviderInfo{ID: id, Label: p.Label, Family: family, Summary: sum, Config: p.Client}
		info.SpendLimitEligible = s.spendLimitEligible(id)
		_, _, info.Testable = probeRoute(id, s.routes)
		for _, r := range groups[id] {
			info.Routes = append(info.Routes, r.Name)
		}
		if info.Config != nil {
			info.ConfigYAML, _ = proxyprofile.MarshalClientProviderYAML(*info.Config)
		}
		infos = append(infos, info)
	}
	routes := make([]adminRouteInfo, 0, len(s.config.Routes))
	for _, r := range s.config.Routes {
		routes = append(routes, adminRouteInfo{r, r.Profile, routeServes(r, families[r.Provider])})
	}
	return infos, routes
}
