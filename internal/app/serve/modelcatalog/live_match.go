package modelcatalog

import (
	"cmp"
	"slices"
	"strings"
	"unicode"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/modelpolicy"
)

const LiveMaxMatches = 5

type LiveRef struct {
	Provider string   `json:"provider"`
	Model    string   `json:"model"`
	Label    string   `json:"label"`
	Effort   string   `json:"effort,omitempty"`
	Efforts  []string `json:"efforts,omitempty"`
}

func (ref LiveRef) PolicyModel() string {
	if ref.Effort != "" {
		return ref.Model + "-" + ref.Effort
	}
	return ref.Model
}

type LiveCandidate struct {
	Ref                              LiveRef
	Upstream                         string
	CatalogRank, RecentRank          int
	CurrentProvider, DefaultProvider bool
}

// BuildRecentRanks merges local model history and recent session pairs into MRU rank order.
func BuildRecentRanks(sessions [][2]string) map[string]int {
	ranks := map[string]int{}
	put := func(p, m string) {
		k := strings.ToLower(p) + "\x00" + strings.ToLower(m)
		if _, ok := ranks[k]; !ok {
			ranks[k] = len(ranks)
		}
	}
	add := func(p, m string) {
		if p, m = strings.TrimSpace(p), strings.TrimSpace(m); p != "" && m != "" {
			if base, effort := llm.BaseModelAndEffortForProvider(p, m); effort != "" && base != "" {
				put(p, base)
			}
			put(p, m)
		}
	}
	if history, err := config.LoadModelHistory(); err == nil {
		for _, e := range history {
			if p, m, ok := strings.Cut(strings.TrimSpace(e.Model), ":"); ok {
				add(p, m)
			}
		}
	}
	for _, pair := range sessions {
		add(pair[0], pair[1])
	}
	return ranks
}

// LiveEfforts applies session restrictions to provider-filtered picker choices.
func LiveEfforts(cfg *config.Config, provider string, opt core.ModelMentionOption, policy modelpolicy.Policy, agentName string) []string {
	if len(policy.Rules) == 0 {
		return opt.Efforts
	}
	var efforts []string
	for _, effort := range opt.Efforts {
		if policy.CheckWithConfig(cfg, agentName, provider, opt.ID+"-"+effort) == nil {
			efforts = append(efforts, effort)
		}
	}
	return efforts
}

// AppendLiveCandidates filters provider mention options through session/provider policy.
func AppendLiveCandidates(out []LiveCandidate, cfg *config.Config, provider string, opts []core.ModelMentionOption, policy modelpolicy.Policy, agentName, currentProvider string, recent map[string]int) []LiveCandidate {
	isCurrent := strings.EqualFold(provider, strings.TrimSpace(currentProvider))
	isDefault := cfg != nil && strings.EqualFold(provider, strings.TrimSpace(cfg.DefaultProvider))
	for rank, opt := range opts {
		id := strings.TrimSpace(opt.ID)
		if id == "" || policy.CheckWithConfig(cfg, agentName, provider, id) != nil {
			continue
		}
		recentRank := -1
		if r, ok := recent[strings.ToLower(provider)+"\x00"+strings.ToLower(id)]; ok {
			recentRank = r
		}
		efforts := LiveEfforts(cfg, provider, opt, policy, agentName)
		out = append(out, LiveCandidate{
			Ref:         LiveRef{Provider: provider, Model: id, Label: cmp.Or(strings.TrimSpace(opt.Name), id), Efforts: efforts},
			Upstream:    config.UpstreamModelForProviderModel(cfg, provider, id),
			CatalogRank: rank, RecentRank: recentRank, CurrentProvider: isCurrent, DefaultProvider: isDefault,
		})
	}
	return out
}

// ScopeLiveQuery parses an optional provider:model prefix or explicit provider filter.
func ScopeLiveQuery(cfg *config.Config, eligible []string, query, provider string) ([]string, string, bool) {
	query, provider = strings.TrimSpace(query), strings.TrimSpace(provider)
	if prefix, rest, hasColon := strings.Cut(query, ":"); hasColon {
		prefix = strings.TrimSpace(prefix)
		if matched, ok := matchFold(eligible, prefix); ok {
			if provider != "" && !strings.EqualFold(provider, matched) {
				return nil, "", false
			}
			return []string{matched}, strings.TrimSpace(rest), true
		}
		if isKnownProvider(cfg, prefix) {
			return nil, "", false
		}
	}
	if provider != "" {
		if matched, ok := matchFold(eligible, provider); ok {
			return []string{matched}, query, true
		}
		return nil, "", false
	}
	return eligible, query, true
}

// MatchLive deduplicates, matches, ranks, and caps live model candidates to LiveMaxMatches.
func MatchLive(cfg *config.Config, candidates []LiveCandidate, eligible []string, query string) ([]LiveRef, bool, bool) {
	deduped := dedupeCandidates(cfg, candidates)
	if len(deduped) == 0 {
		return nil, false, false
	}
	if query = strings.TrimSpace(query); query == "" {
		slices.SortFunc(deduped, compareBrowse)
		out := make([]LiveRef, min(len(deduped), LiveMaxMatches))
		for i := range out {
			out[i] = deduped[i].Ref
		}
		return out, len(deduped) > LiveMaxMatches, false
	}
	groups, flat, compact, hasLetters := parseQuery(query)
	type scoredItem struct {
		c    LiveCandidate
		tier int
	}
	var scored []scoredItem
	var counts [6]int
	var tier2Provider string
	var tier3Providers []string
	for _, c := range deduped {
		if tier := scoreCandidate(c, query, groups, flat, compact); tier > 0 {
			scored = append(scored, scoredItem{c: c, tier: tier})
			counts[tier]++
			if tier == 2 {
				tier2Provider = c.Ref.Provider
			} else if tier == 3 {
				tier3Providers = append(tier3Providers, c.Ref.Provider)
			}
		}
	}
	if len(scored) == 0 {
		return nil, false, false
	}
	exact := isExact(query, eligible, compact, hasLetters, counts, tier2Provider, tier3Providers)
	// A spoken provider prefix ("ChatGPT Astra") can identify a single
	// candidate without a colon. Require a whole-name match on the remainder;
	// never narrow away a competing label such as "Gemini Neon" on agy-bin.
	if len(scored) == 1 && scored[0].tier == 4 {
		c := scored[0].c
		if prefix, rest, ok := strings.Cut(query, " "); ok && strings.EqualFold(prefix, c.Ref.Provider) {
			groups, flat, compact, letters := parseQuery(rest)
			tier := scoreCandidate(c, rest, groups, flat, compact)
			exact = tier == 1 || tier == 2 || tier == 3 && letters && len(compact) >= 2
		}
	}
	slices.SortFunc(scored, func(a, b scoredItem) int {
		at, bt := a.tier, b.tier
		if !exact {
			if at == 4 {
				at = 3
			}
			if bt == 4 {
				bt = 3
			}
		}
		return cmp.Or(cmp.Compare(at, bt), compareBrowse(a.c, b.c))
	})
	out := make([]LiveRef, min(len(scored), LiveMaxMatches))
	for i := range out {
		out[i] = scored[i].c.Ref
	}
	return out, len(scored) > LiveMaxMatches, exact
}

func isExact(query string, eligible []string, compact string, hasLetters bool, counts [6]int, tier2Provider string, tier3Providers []string) bool {
	switch {
	case counts[1] == 1:
		return true
	case counts[1] > 1:
		return false
	case counts[2] == 1:
		return !slices.ContainsFunc(tier3Providers, func(p string) bool { return !strings.EqualFold(p, tier2Provider) })
	case counts[2] == 0 && counts[3] == 1 && counts[4] == 0 && hasLetters && len(compact) >= 2:
		_, isProvider := matchFold(eligible, query)
		return !isProvider
	default:
		return false
	}
}

func scoreCandidate(c LiveCandidate, raw string, groups [][]string, flat []string, compact string) int {
	if strings.EqualFold(c.Ref.Model, raw) {
		return 1
	}
	if c.Ref.Label != "" && strings.EqualFold(c.Ref.Label, raw) {
		return 2
	}
	modelToks, labelToks := alnumTokens(c.Ref.Model), alnumTokens(c.Ref.Label)
	if len(groups) > 0 && (matchGroups(modelToks, groups) || matchGroups(labelToks, groups)) {
		return 3
	}
	combined := append(append(alnumTokens(c.Ref.Provider), modelToks...), labelToks...)
	if len(groups) > 0 && matchGroups(combined, groups) {
		return 4
	}
	if len(flat) > 0 && !slices.ContainsFunc(flat, func(q string) bool {
		return !slices.ContainsFunc(combined, func(tok string) bool { return strings.HasPrefix(tok, q) })
	}) {
		return 5
	}
	if len(compact) >= 2 && slices.ContainsFunc([]string{c.Ref.Model, c.Ref.Label, c.Ref.Provider + c.Ref.Model}, func(s string) bool {
		return strings.Contains(compactAlnum(s), compact)
	}) {
		return 5
	}
	return 0
}

// Collapse effort variants only if their selectable base is present. Index
// candidates before comparing: large catalogs must not require pairwise checks.
func dedupeCandidates(cfg *config.Config, in []LiveCandidate) []LiveCandidate {
	type key struct{ provider, model string }
	index := make(map[key]int, len(in))
	for i, c := range in {
		index[key{c.Ref.Provider, c.Ref.Model}] = i
	}
	seen := make(map[key]bool, len(in))
	out := make([]LiveCandidate, 0, len(in))
	for _, c := range in {
		p, id := c.Ref.Provider, c.Ref.Model
		if dash := strings.LastIndexByte(id, '-'); dash > 0 {
			if i, ok := index[key{p, id[:dash]}]; ok && llm.IsModelOrEffortVariantForConfig(cfg, p, id, id[:dash]) {
				c.Ref, c.Upstream = in[i].Ref, in[i].Upstream
			}
		}
		k := key{p, strings.ToLower(cmp.Or(c.Upstream, c.Ref.Model))}
		if !seen[k] {
			seen[k] = true
			out = append(out, c)
		}
	}
	return out
}

func compareBrowse(a, b LiveCandidate) int {
	bucket := func(c LiveCandidate) int {
		switch {
		case c.CurrentProvider && c.RecentRank >= 0:
			return 0
		case c.CurrentProvider:
			return 1
		case c.RecentRank >= 0:
			return 2
		case c.DefaultProvider:
			return 3
		default:
			return 4
		}
	}
	recentCmp := 0
	if a.RecentRank >= 0 && b.RecentRank >= 0 {
		recentCmp = cmp.Compare(a.RecentRank, b.RecentRank)
	}
	return cmp.Or(cmp.Compare(bucket(a), bucket(b)), recentCmp, cmp.Compare(a.CatalogRank, b.CatalogRank), cmp.Compare(a.Ref.Provider, b.Ref.Provider), cmp.Compare(a.Ref.Model, b.Ref.Model))
}

func parseQuery(raw string) (groups [][]string, flat []string, compact string, hasLetters bool) {
	compact = compactAlnum(raw)
	hasLetters = strings.ContainsFunc(compact, unicode.IsLetter)
	for _, seg := range strings.FieldsFunc(raw, func(r rune) bool { return r != '.' && !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if subs := alnumTokens(seg); len(subs) > 0 {
			groups = append(groups, subs)
			flat = append(flat, subs...)
		}
	}
	return groups, flat, compact, hasLetters
}

func alnumTokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

func compactAlnum(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func matchGroups(tokens []string, groups [][]string) bool {
	for _, g := range groups {
		found := false
		for i := 0; i <= len(tokens)-len(g); i++ {
			if slices.Equal(tokens[i:i+len(g)], g) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func matchFold(values []string, target string) (string, bool) {
	for _, v := range values {
		if strings.EqualFold(v, target) {
			return v, true
		}
	}
	return "", false
}

func isKnownProvider(cfg *config.Config, name string) bool {
	lower := strings.ToLower(name)
	if lower == "" {
		return false
	}
	if _, ok := config.BuiltinProvider(lower); ok || lower == "debug" {
		return true
	}
	if cfg != nil {
		for k := range cfg.Providers {
			if strings.EqualFold(k, name) {
				return true
			}
		}
	}
	return false
}
