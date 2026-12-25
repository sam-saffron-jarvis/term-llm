package providerrename

import (
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/app/proxy/routeconfig"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func config(routes ...string) routeconfig.Config {
	c := routeconfig.Config{Providers: map[string]providerplan.Provider{}, Defaults: map[string]string{}}
	for _, r := range routes {
		provider, name, _ := strings.Cut(r, "/")
		c.Providers[provider] = providerplan.Provider{Label: "label"}
		c.Routes = append(c.Routes, providerplan.Route{Name: name, Provider: provider})
	}
	return c
}

func TestApplyRenamesOnlyRoutesNamedAfterTheProvider(t *testing.T) {
	before := config("a/a", "a/a-usage", "a/ab", "a/other", "b/a-b")
	c := before
	must.NoErr(t, must.ErrOf(Apply(&c, "a", "new")))
	var got []string
	for _, r := range c.Routes {
		got = append(got, r.Provider+"/"+r.Name)
	}
	if want := "new/new new/new-usage new/ab new/other b/a-b"; strings.Join(got, " ") != want {
		t.Fatalf("routes = %v, want %s", got, want)
	}
	if before.Routes[0].Name != "a" || before.Providers["a"].Label == "" {
		t.Fatalf("the active configuration changed: %+v", before)
	}
}

func TestApplyRejectsRouteNameConflicts(t *testing.T) {
	for to, routes := range map[string][]string{
		"b":                     {"a/a", "c/b"},
		"a-usage":               {"a/a", "a/a-usage"},
		strings.Repeat("x", 64): {"a/a", "a/a-usage"},
	} {
		c := config(routes...)
		if _, err := Apply(&c, "a", to); err == nil {
			t.Errorf("renamed %v to %s", routes, to)
		}
	}
}

func TestRatesNeverMergesPriceCards(t *testing.T) {
	r := Rename{routes: map[string]string{"a": "b"}}
	if _, err := r.Rates([]pricing.MoneyRate{{Provider: "a"}, {Provider: "b"}}); err == nil {
		t.Fatal("merged price cards for two routes")
	}
}
