// Package providerrename renames a stored proxy provider while keeping its client approvals, defaults and price cards.
package providerrename

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/app/proxy/routeconfig"
	"github.com/term-llm/term-llm/internal/proxyprofile"
)

// Rename holds the old and new names of a provider's routes. The zero value
// renames nothing.
type Rename struct {
	from, to string
	previous []string
	routes   map[string]string
}

// Apply renames a provider and the routes named after it. It replaces, rather
// than changes, the slices and maps that c shares with the active config. Local
// prefixes don't change, so URLs that clients already use keep working.
func Apply(c *routeconfig.Config, from, to string) (Rename, error) {
	if !providerplan.Slug.MatchString(to) {
		return Rename{}, errors.New("Provider name must be 1–64 letters, numbers, hyphens or underscores, starting with a letter or number")
	}
	if _, exists := c.Providers[to]; exists {
		return Rename{}, fmt.Errorf("Provider name %s already exists", to)
	}
	profile := providerplan.PrimaryProfile(from, providerplan.Group(c.Routes)[from])
	if (profile.ClassifyProvider != "" || profile.EmbedProvider != "") && proxyprofile.ReservedAlias(to, profile.ID) {
		return Rename{}, fmt.Errorf("Provider name %s is reserved for a built-in integration", to)
	}
	used := make(map[string]bool, len(c.Routes))
	for _, r := range c.Routes {
		used[r.Name] = true
	}
	previous := []string{from}
	renamed := make(map[string]string)
	routes := slices.Clone(c.Routes)
	for i, r := range routes {
		if r.Provider != from {
			continue
		}
		if r.Name != from {
			previous = append(previous, r.Name)
		}
		routes[i].Provider = to
		suffix, ok := strings.CutPrefix(r.Name, from)
		if !ok || suffix != "" && suffix[0] != '-' {
			continue
		}
		name := to + suffix
		if used[name] {
			return Rename{}, fmt.Errorf("Route name %s is already used", name)
		}
		if !providerplan.Slug.MatchString(name) {
			return Rename{}, fmt.Errorf("Route name %s would be longer than 64 characters; choose a shorter provider name", name)
		}
		routes[i].Name, renamed[r.Name] = name, name
	}
	providers := maps.Clone(c.Providers)
	p := providers[from]
	if p.Label == from { // The label was only repeating the name.
		p.Label = to
	}
	delete(providers, from)
	providers[to] = p
	defaults := maps.Clone(c.Defaults)
	for slot, route := range defaults {
		if name, ok := renamed[route]; ok {
			defaults[slot] = name
		}
	}
	c.Routes, c.Providers, c.Defaults = routes, providers, defaults
	return Rename{routes: renamed, from: from, to: to, previous: previous}, nil
}

// Rates moves price cards, which match route names. Cards left behind by a
// deleted route with the new name are never merged with the renamed ones.
func (r Rename) Rates(rates []pricing.MoneyRate) ([]pricing.MoneyRate, error) {
	rates = slices.Clone(rates)
	for from, to := range r.routes {
		has := func(name string) bool {
			return slices.ContainsFunc(rates, func(rate pricing.MoneyRate) bool { return rate.Provider == name })
		}
		if has(from) && has(to) {
			return nil, fmt.Errorf("Price cards exist for both %s and %s; remove one set on Home before renaming", from, to)
		}
		for i := range rates {
			if rates[i].Provider == from {
				rates[i].Provider = to
			}
		}
	}
	return rates, nil
}

// Save moves grants and pending native sign-ins to the new route names. Call it
// before stale grants are removed, in the transaction that saves the
// configuration. Request and spending history keeps the name it was recorded under.
func (r Rename) Save(ctx context.Context, tx *sql.Tx, money routeconfig.MoneySettings, revision int64) error {
	if r.from != "" {
		// Older money rows only identify the route. A later reuse of the old
		// name must never inherit that provider's spending or its identity.
		if _, err := tx.ExecContext(ctx, "UPDATE spend_renames SET provider=? WHERE provider=?", r.to, r.from); err != nil {
			return fmt.Errorf("carry previous spending: %w", err)
		}
		for _, name := range r.previous {
			if _, err := tx.ExecContext(ctx, "INSERT INTO spend_renames(previous,through_revision,provider) VALUES(?,?,?)", name, revision-1, r.to); err != nil {
				return fmt.Errorf("carry spending for %s: %w", name, err)
			}
		}
	}
	if len(r.routes) == 0 {
		return nil
	}
	for from, to := range r.routes {
		for _, table := range []string{"grants", "claude_shared_enrollment"} {
			// No route has the new name yet, so any row using it is stale and
			// must not become an approval.
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE route=?", to); err != nil {
				return fmt.Errorf("clear stale %s: %w", table, err)
			}
			if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET route=? WHERE route=?", to, from); err != nil {
				return fmt.Errorf("rename route in %s: %w", table, err)
			}
		}
	}
	settings, err := json.Marshal(money)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE money_settings SET data=? WHERE id=1", string(settings)); err != nil {
		return fmt.Errorf("rename route in price cards: %w", err)
	}
	return nil
}
