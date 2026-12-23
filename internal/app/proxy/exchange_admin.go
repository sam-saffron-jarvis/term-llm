package proxy

import (
	"fmt"
	"maps"
	"net/http"
	"slices"

	"github.com/term-llm/term-llm/internal/app/proxy/exchange"
	"github.com/term-llm/term-llm/internal/app/proxy/providerrename"
	"github.com/term-llm/term-llm/internal/app/proxy/secretbox"
)

func compileExchanges(cfg Config, secrets map[string]material) (map[string]*exchange.Source, error) {
	configs := cfg.Exchanges
	if len(configs) > 128 {
		return nil, fmt.Errorf("at most 128 credential exchanges")
	}
	sources := make(map[string]*exchange.Source, len(configs))
	for _, name := range slices.Sorted(maps.Keys(configs)) {
		if !slug.MatchString(name) {
			return nil, fmt.Errorf("invalid exchange name")
		}
		c := configs[name]
		m, present := secrets[c.Secret]
		var src *exchange.Source
		var err error
		if ref := cfg.Secrets[c.Secret]; !present && ref.Stored != "" && secretbox.IsStructured(ref.Format) {
			src, err = exchange.Waiting(c, ref.Format)
		} else {
			src, err = exchange.Compile(c, m.Format, m.Value)
		}
		if err != nil {
			return nil, fmt.Errorf("exchange %s: %w", name, err)
		}
		sources[name] = src
	}
	return sources, nil
}

// The exchange is part of the relay's authority. Its signing key may rotate in
// place; a different resolved principal is a new authority, which only an
// administrator's own edit carries existing grants over to (see rebindGrants).
func bindExchange(ar *activeRoute, sources map[string]*exchange.Source) error {
	for key, rule := range ar.SetHeaders {
		if rule.Exchange == "" {
			continue
		}
		src := sources[rule.Exchange]
		if src == nil {
			return fmt.Errorf("unknown credential exchange")
		}
		origin, err := Origin(src.AllowedOrigin())
		if err != nil || ar.origin != origin || !ar.Relay {
			return fmt.Errorf("credential exchange does not allow this upstream origin")
		}
		ar.exchange, ar.exchangeHeader = src, http.CanonicalHeaderKey(key)
		scope := routeScope(ar.Route)
		scope.Exchange = rule.Exchange + ":" + src.Fingerprint()
		ar.authority = scope.Destination(ar.Upstream, ar.origin, ar.target)
	}
	return nil
}
func (s *snapshot) exchangeStatus() map[string]exchange.Status {
	out := make(map[string]exchange.Status, len(s.exchanges))
	for name, src := range s.exchanges {
		out[name] = src.Status()
	}
	return out
}

func (s *Service) exchangeAPI(w http.ResponseWriter, r *http.Request, path string) bool {
	switch {
	case path == "exchanges/test" && r.Method == http.MethodPost:
		s.testExchange(w, r)
	case path == "exchanges" && (r.Method == http.MethodPut || r.Method == http.MethodDelete):
		s.changeExchange(w, r)
	default:
		return false
	}
	return true
}
func (s *Service) changeExchange(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Revision int64            `json:"revision"`
		Name     string           `json:"name"`
		Exchange *exchange.Config `json:"exchange"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.checkConfigEdit(w, in.Revision) {
		return
	}
	if !slug.MatchString(in.Name) {
		fail(w, 400, "Enter a valid exchange name")
		return
	}
	c := s.snap.config
	c.Exchanges = maps.Clone(c.Exchanges)
	if r.Method == http.MethodDelete {
		if _, exists := c.Exchanges[in.Name]; !exists {
			fail(w, 404, "Exchange not found")
			return
		}
		for _, ar := range s.snap.routes {
			if ar.exchange == s.snap.exchanges[in.Name] {
				fail(w, 409, "Remove the exchange from all relays before deleting it")
				return
			}
		}
		delete(c.Exchanges, in.Name)
	} else {
		if in.Exchange == nil {
			fail(w, 400, "Exchange configuration required")
			return
		}
		if c.Exchanges == nil {
			c.Exchanges = make(map[string]exchange.Config)
		}
		c.Exchanges[in.Name] = *in.Exchange
	}
	s.commitProviderEdit(w, r, c, s.snap.secrets, "", nil, http.StatusOK, providerrename.Rename{})
}

// A draft test always uses an isolated source, never the live token cache.
func (s *Service) testExchange(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Exchange exchange.Config `json:"exchange"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if s.opts.ConfigFile != "" {
		fail(w, 409, "Draft tests require UI-managed exchanges")
		return
	}
	s.mu.RLock()
	m := s.snap.secrets[in.Exchange.Secret]
	s.mu.RUnlock()
	src, err := exchange.Compile(in.Exchange, m.Format, m.Value)
	if err == nil {
		err = src.Test(r.Context())
	}
	if err != nil {
		jsonReply(w, 200, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	jsonReply(w, 200, map[string]bool{"ok": true})
}
