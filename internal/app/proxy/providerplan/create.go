package providerplan

import (
	"cmp"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/proxyprofile"
)

type Create struct {
	Client   json.RawMessage `json:"client,omitempty"` // Validated like the client config editor.
	Family   string          `json:"family,omitempty"`
	Route    *Route          `json:"route,omitempty"`
	Revision int64           `json:"revision"`
	Name     string          `json:"name"`
	Label    string          `json:"label"`
	Preset   string          `json:"preset"`
	Model    string          `json:"model,omitempty"` // Embedding model advertised to clients.
	Routes   []RouteInput    `json:"routes"`
	Value    string          `json:"value,omitempty"`
	Secret   string          `json:"secret,omitempty"`
}

type RouteInput struct {
	Name        string `json:"name"`
	Profile     string `json:"profile"`
	LocalPrefix string `json:"local_prefix,omitempty"`
	Upstream    string `json:"upstream,omitempty"`
	Account     string `json:"account,omitempty"`
	AllowHTTP   bool   `json:"allow_insecure_http,omitempty"`
	Enabled     *bool  `json:"enabled,omitempty"`
}

func (c *Plan) Add(in Create, presets Presets) error {
	if in.Family == "" && in.Route == nil {
		preset, ok := presets.Find(in.Preset)
		if !ok {
			return errors.New("Unknown provider preset")
		}
		if (preset.Family == "classification" || preset.NamedEmbedding) && proxyprofile.ReservedAlias(in.Name, preset.ID) {
			return errors.New("Provider name is reserved by a built-in integration; choose another name")
		}
		if preset.NamedEmbedding != (strings.TrimSpace(in.Model) != "") {
			if preset.NamedEmbedding {
				return errors.New("Enter the embedding model that clients should use")
			}
			return errors.New("This preset does not take an embedding model")
		}
		return c.addPresetProvider(in, preset, presets)
	}
	if in.Family != RelayFamily || in.Route == nil || in.Preset != "" || len(in.Routes) != 0 || len(in.Client) != 0 {
		return errors.New("A relay provider requires family relay and one route, not a preset")
	}
	r := *in.Route
	if r.Provider != "" && r.Provider != in.Name {
		return errors.New("The relay route must belong to the new provider")
	}
	r.Provider = in.Name
	if r.Name == "" {
		r.Name = in.Name
	}
	if in.Secret != "" && !slices.Contains(SecretReferences([]Route{r})[in.Secret], r.Name) {
		return errors.New("The relay route must reference the selected secret in set_headers")
	}
	c.Routes = append(slices.Clone(c.Routes), r)
	c.Providers = maps.Clone(c.Providers)
	if c.Providers == nil {
		c.Providers = make(map[string]Provider)
	}
	c.Providers[in.Name] = Provider{Family: RelayFamily, Label: strings.TrimSpace(in.Label)}
	return nil
}

func (c *Plan) addPresetProvider(in Create, preset Preset, presets Presets) error {
	offered := providerPresetCompanions(preset)
	if len(in.Routes) == 0 {
		for _, profile := range offered {
			name := profile
			if profile == in.Preset {
				name = in.Name
			} else if in.Name != in.Preset {
				name = in.Name + "-" + strings.TrimPrefix(profile, in.Preset+"-")
			}
			in.Routes = append(in.Routes, RouteInput{Name: name, Profile: profile})
		}
	}
	c.Routes = slices.Clone(c.Routes)
	var account string
	for _, choice := range in.Routes {
		if choice.Profile == "" {
			choice.Profile = in.Preset
		}
		if !slices.Contains(offered, choice.Profile) {
			return errors.New("Route profile is not part of this preset")
		}
		p, _ := presets.Find(choice.Profile)
		usesKey := p.AccountKind == "" && (p.Auth.Header != "" || len(p.Rules) != 0)
		if (p.AccountKind != "") != (choice.Account != "") || in.Secret != "" && !usesKey {
			return errors.New("The selected preset does not support that credential source")
		}
		if account != "" && choice.Account != account {
			return errors.New("All provider routes must use the same account")
		}
		account = choice.Account
		if usesKey && in.Secret == "" && p.ID != "vllm" && p.ID != "openai-compatible" && !p.NamedEmbedding {
			return errors.New("This preset requires a secret")
		}
		r := p.NewRoute(in.Name, choice.Name, in.Secret)
		r.Account, r.AllowHTTP = choice.Account, choice.AllowHTTP || p.Billing == "local"
		if choice.LocalPrefix != "" {
			r.LocalPrefix = choice.LocalPrefix
		}
		if choice.Upstream != "" && len(r.Rules) == 0 {
			r.Upstream = choice.Upstream
		}
		if choice.Enabled != nil {
			r.Enabled = *choice.Enabled
		}
		c.Routes = append(c.Routes, r)
	}
	c.Providers = maps.Clone(c.Providers)
	if c.Providers == nil {
		c.Providers = make(map[string]Provider)
	}
	p := Provider{Label: cmp.Or(strings.TrimSpace(in.Label), preset.Label)}
	if len(in.Client) != 0 {
		if preset.Family != "inference" {
			return errors.New("Only inference presets accept client configuration")
		}
		cfg, err := proxyprofile.ParseClientProviderJSON(in.Client)
		if err != nil {
			return err
		}
		if !cfg.IsZero() {
			p.Client = &cfg
		}
	} else if preset.NamedEmbedding {
		p.Client = &proxyprofile.ClientProviderConfig{Model: strings.TrimSpace(in.Model)}
	}
	c.Providers[in.Name] = p
	return nil
}

// Prune deletes, in place, the providers and defaults left without a route by
// removing some of the previous routes.
func (c Plan) Prune(defaults map[string]string, previous []Route) {
	remaining := Group(c.Routes)
	names := make(map[string]bool, len(c.Routes))
	for _, route := range c.Routes {
		names[route.Name] = true
	}
	for _, old := range previous {
		if len(remaining[old.Provider]) == 0 {
			delete(c.Providers, old.Provider)
		}
		if !names[old.Name] {
			maps.DeleteFunc(defaults, func(_, name string) bool { return name == old.Name })
		}
	}
}

func SecretReferences(routes []Route) map[string][]string {
	out := make(map[string][]string)
	for _, r := range routes {
		keys := make(map[string]bool)
		add := func(headers map[string]HeaderRule) {
			for _, h := range headers {
				if h.Secret != "" {
					keys[h.Secret] = true
				}
			}
		}
		add(r.SetHeaders)
		for _, child := range r.Rules {
			add(child.SetHeaders)
		}
		for name := range keys {
			out[name] = append(out[name], r.Name)
		}
	}
	return out
}
