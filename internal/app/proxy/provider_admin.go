package proxy

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/app/proxy/providerrename"
	"github.com/term-llm/term-llm/internal/app/proxy/secretbox"
)

type providerCreateInput = providerplan.Create
type providerRouteInput = providerplan.RouteInput

var routeSecretReferences = providerplan.SecretReferences

func (s *Service) createProvider(w http.ResponseWriter, r *http.Request) {
	var in providerCreateInput
	if !readJSON(w, r, &in) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.checkConfigEdit(w, in.Revision) {
		return
	}
	c, secrets, addSecret, ok := s.snap.prepareProvider(w, in)
	if !ok {
		return
	}
	s.commitProviderEdit(w, r, c, secrets, addSecret, nil, http.StatusCreated, providerrename.Rename{})
}

// prepareProvider is shared by creation and testing. It only changes private copies.
func (snap *snapshot) prepareProvider(w http.ResponseWriter, in providerCreateInput) (Config, map[string]material, string, bool) {
	c := snap.config
	if !slug.MatchString(in.Name) {
		fail(w, 400, "Provider name must be a slug")
		return Config{}, nil, "", false
	}
	if _, exists := c.Providers[in.Name]; exists {
		fail(w, 409, "Provider name already exists")
		return Config{}, nil, "", false
	}
	secrets := make(map[string]material, len(snap.secrets)+1)
	maps.Copy(secrets, snap.secrets)
	var addSecret string
	if in.Value != "" {
		if _, exists := secrets[in.Name]; exists || in.Secret != "" || len(secrets) >= 256 {
			fail(w, 409, "Cannot create a new secret; choose an existing secret or another provider name")
			return Config{}, nil, "", false
		}
		if !validSecretValue(in.Value) {
			fail(w, 400, "Enter a nonempty single-line secret (maximum 16 KiB)")
			return Config{}, nil, "", false
		}
		addSecret, in.Secret = in.Name, in.Name
		secrets[in.Name] = material{Value: in.Value}
	} else if _, exists := secrets[in.Secret]; in.Secret != "" && !exists {
		fail(w, 400, "Secret does not exist")
		return Config{}, nil, "", false
	}
	if err := addProvider(&c, in); err != nil {
		fail(w, 400, err.Error())
		return Config{}, nil, "", false
	}
	return c, secrets, addSecret, true
}

func addProvider(c *Config, in providerCreateInput) error {
	plan := providerplan.Plan{Routes: c.Routes, Providers: c.Providers}
	if err := plan.Add(in, routePresets); err != nil {
		return err
	}
	c.Routes, c.Providers = plan.Routes, plan.Providers
	return nil
}

func (s *Service) changeProvider(w http.ResponseWriter, r *http.Request, name string) {
	var in struct {
		Revision int64   `json:"revision"`
		Name     string  `json:"name"` // Omit to keep the current name.
		Label    *string `json:"label"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.checkConfigEdit(w, in.Revision) {
		return
	}
	c := s.snap.config
	p, ok := c.Providers[name]
	if !ok {
		fail(w, 404, "Unknown provider")
		return
	}
	c.Providers = maps.Clone(c.Providers)
	secrets := s.snap.secrets
	var remove []string
	var rename providerrename.Rename
	if r.Method == http.MethodPut {
		if in.Label != nil {
			p.Label = strings.TrimSpace(*in.Label)
			c.Providers[name] = p
		}
		if in.Name != "" && in.Name != name {
			var err error
			if rename, err = providerrename.Apply(&c, name, in.Name); err != nil {
				fail(w, 400, err.Error())
				return
			}
		}
	} else {
		c.Routes = slices.DeleteFunc(slices.Clone(c.Routes), func(r Route) bool { return r.Provider == name })
		c.Defaults = maps.Clone(c.Defaults)
		c.Secrets = maps.Clone(c.Secrets)
		pruneDeletedRoutes(&c, s.snap.config.Routes)
		secrets = maps.Clone(secrets)
		remaining := routeSecretReferences(c.Routes)
		for key := range routeSecretReferences(providerRoutes(s.snap.config)[name]) {
			if len(remaining[key]) == 0 {
				delete(secrets, key)
				delete(c.Secrets, key)
				remove = append(remove, key)
			}
		}
	}
	s.commitProviderEdit(w, r, c, secrets, "", remove, http.StatusOK, rename)
}

func (s *Service) updateDefaults(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Revision int64             `json:"revision"`
		Defaults map[string]string `json:"defaults"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.checkConfigEdit(w, in.Revision) {
		c := s.snap.config
		c.Defaults = in.Defaults
		s.commitProviderEdit(w, r, c, s.snap.secrets, "", nil, http.StatusOK, providerrename.Rename{})
	}
}

func (s *Service) updateStripRequestHeaders(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Revision            int64    `json:"revision"`
		StripRequestHeaders []string `json:"strip_request_headers"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.StripRequestHeaders == nil {
		fail(w, 400, "strip_request_headers must be an array")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.checkConfigEdit(w, in.Revision) {
		c := s.snap.config
		c.StripRequestHeaders = in.StripRequestHeaders
		s.commitProviderEdit(w, r, c, s.snap.secrets, "", nil, http.StatusOK, providerrename.Rename{})
	}
}

func (s *Service) commitProviderEdit(w http.ResponseWriter, r *http.Request, c Config, secrets map[string]material, add string, remove []string, status int, rename providerrename.Rename) {
	var err error
	c.Money, err = s.currentMoneySettingsLocked(r.Context())
	if err != nil {
		fail(w, 503, "Money settings unavailable; configuration unchanged")
		return
	}
	if c.Money.Rates, err = rename.Rates(c.Money.Rates); err != nil {
		fail(w, 409, err.Error())
		return
	}
	next, err := s.snap.recompile(c, secrets)
	if err == nil {
		err = s.validateAccounts(next)
	}
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if err := s.store.saveProviderEdit(r.Context(), next, add, remove, rename); err != nil {
		fail(w, 503, "Could not commit configuration change; active configuration unchanged")
		return
	}
	s.reconcileSockets(next)
	s.publishSnapshotLocked(next)
	jsonReply(w, status, map[string]int64{"revision": next.revision})
}

func (s *store) saveProviderEdit(ctx context.Context, next *snapshot, add string, remove []string, rename providerrename.Rename) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if add != "" {
		if err = secretbox.WriteTextTx(tx, add, next.secrets[add].Value, false); err != nil {
			return err
		}
	}
	// Provider removal owns only plain text keys, never signing secrets.
	for _, name := range remove {
		if _, err = tx.ExecContext(ctx, "DELETE FROM secrets WHERE name=?", name); err != nil {
			return err
		}
	}
	if err = rename.Save(ctx, tx, next.config.Money, next.revision); err != nil {
		return err
	}
	if err = rebindGrants(tx, next); err != nil {
		return err
	}
	if err = saveSetupConfig(ctx, tx, next); err != nil {
		return err
	}
	return tx.Commit()
}
