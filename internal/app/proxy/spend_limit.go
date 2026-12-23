package proxy

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/costs"
	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/app/proxy/providerrename"
)

type spendStatus struct {
	costs.SpendStatus
	LimitMicros int64 `json:"limit_micros"`
}

// A metered primary route may have auxiliary routes (e.g. Gemini Live).
// Admission always applies to the entire provider, never just the primary.
func (snap *snapshot) spendLimitEligible(id string) bool {
	metered := false
	for _, r := range snap.config.Routes {
		if r.Provider != id {
			continue
		}
		if r.Billing != "pay_as_you_go" || r.Relay {
			return false
		}
		metered = metered || r.Usage == "auto"
	}
	return metered
}

type spendRename struct {
	through  int64
	provider string
}

// Admission reads under s.mu; finishes read under ledgerMu. Replacing the
// active set requires both locks, in that order. This keeps terminal SQLite
// writes out of the service lock, even while limits are being switched on.
type providerSpending struct {
	ledgerMu  sync.RWMutex
	active    map[string]*costs.SpendCounter
	hasLimits atomic.Bool // avoid any per-write locking on uncapped WebSockets
	spendAliases
}

type spendAliases map[string][]spendRename

func (aliases spendAliases) owner(name string, revision int64) string {
	for _, rename := range aliases[name] {
		if revision <= rename.through {
			return rename.provider
		}
	}
	return name
}

// A rebuild either sees the durable row or receives the increment, never both.
// Keep this barrier even for an uncapped provider: its first limit may be saved
// between writing the row and updating the counter.
func (s *Service) finishWithSpending(rec *Record, provider string, persist func() error) error {
	p := &s.spending
	p.ledgerMu.RLock()
	defer p.ledgerMu.RUnlock()
	c := p.active[p.owner(provider, rec.Revision)]
	err := persist()
	if c == nil {
		return err
	}
	// Retry only the local, idempotent request/money pair, never the upstream.
	// An isolated transient write error shouldn't disable a whole month's use.
	if err != nil {
		err = persist()
	}
	c.Record(time.Now(), rec.Started, rec.CallerID, requestMoneyRecord(*rec))
	if err != nil {
		c.Fail()
	}
	return err
}

func (s *Service) spendStatusLocked(id string, now time.Time, clients bool) spendStatus {
	limit := s.snap.config.Providers[id].SpendLimit
	if limit == nil {
		return spendStatus{}
	}
	return spendStatus{SpendStatus: s.spending.active[id].Status(now, clients), LimitMicros: limit.LimitMicros}
}

func (s *Service) addSpendStatusLocked(providers []adminProviderInfo, now time.Time) {
	for i := range providers {
		if status := s.spendStatusLocked(providers[i].ID, now, true); status.LimitMicros > 0 {
			providers[i].SpendLimit = &status
		}
	}
}

func (s *spendStatus) blocked() bool {
	return s.LimitMicros > 0 && (s.Unavailable || s.Unpriced != 0 || s.SpentMicros >= s.LimitMicros)
}

func (status *spendStatus) refuse(w http.ResponseWriter, id string, started time.Time) {
	if status.Loading {
		w.Header().Set("Retry-After", "1")
		http.Error(w, id+": checking earlier spending; retry shortly", http.StatusServiceUnavailable)
		return
	}
	code, reason := http.StatusTooManyRequests, "spending limit reached"
	if status.Unavailable || status.Unpriced != 0 {
		code, reason = http.StatusServiceUnavailable, "spending paused: cannot verify USD costs"
	}
	seconds := max(1, int((status.ResetsAt.Sub(started)+time.Second-1)/time.Second))
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	message := fmt.Sprintf("%s: %s; resets at %s", id, reason, status.ResetsAt.Format(time.RFC3339))
	http.Error(w, message, code)
}

func (s *Service) spendPreview(w http.ResponseWriter, r *http.Request, id string) {
	period := r.URL.Query().Get("period")
	if period != "day" && period != "month" {
		fail(w, 400, "Choose day or month")
		return
	}
	// A preview is advisory. Do not hold up configuration writers while
	// reading history. Saving checks the revision and seeds independently.
	s.mu.RLock()
	snap := s.snap
	now := time.Now()
	current := s.spendStatusLocked(id, now, false)
	s.mu.RUnlock()
	if !snap.spendLimitEligible(id) {
		fail(w, 404, "Unknown or unmetered provider")
		return
	}
	if current.Period == period {
		jsonReply(w, 200, current.SpendStatus)
		return
	}
	counter := costs.NewSpendCounter(period, snap.billingLocation, now)
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	select {
	case s.store.spendPreviews <- struct{}{}:
		defer func() { <-s.store.spendPreviews }()
	case <-ctx.Done():
		fail(w, 503, "Spending history busy")
		return
	}
	scan, err := s.store.beginSpendScan(ctx, map[string]*costs.SpendCounter{id: counter})
	if err != nil || scan.run(ctx, snap.config) != nil {
		fail(w, 503, "Spending history unavailable")
		return
	}
	jsonReply(w, 200, counter.Status(scan.cut, false))
}

func (s *Service) spendLimitAPI(w http.ResponseWriter, r *http.Request, id string) {
	switch r.Method {
	case http.MethodGet:
		s.spendPreview(w, r, id)
	case http.MethodPut:
		var in struct {
			Revision int64                    `json:"revision"`
			Limit    *providerplan.SpendLimit `json:"spend_limit"`
		}
		// Only an explicit null removes the limit. An omitted field fails
		// validation like an empty object, rather than turning protection off.
		in.Limit = &providerplan.SpendLimit{}
		if !readJSON(w, r, &in) {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.checkConfigEdit(w, in.Revision) {
			return
		}
		c := s.snap.config
		p, ok := c.Providers[id]
		if !ok {
			fail(w, 404, "Unknown provider")
			return
		}
		c.Providers = maps.Clone(c.Providers)
		p.SpendLimit = in.Limit
		c.Providers[id] = p
		s.commitProviderEdit(w, r, c, s.snap.secrets, "", nil, 200, providerrename.Rename{})
	default:
		fail(w, 405, "Method not allowed")
	}
}

// A Responses WebSocket can carry many billable turns. Stop new writes on an
// already-open connection without interrupting the response being read. Check
// the live policy so enabling a limit also covers existing connections.
func (s *Service) socketSpendCheck(id string, revision int64, metered bool) func() bool {
	return func() bool {
		if !s.spending.hasLimits.Load() {
			return true
		}
		s.mu.RLock()
		defer s.mu.RUnlock()
		owner := s.spending.owner(id, revision)
		if !metered {
			return s.snap.config.Providers[owner].SpendLimit == nil
		}
		status := s.spendStatusLocked(owner, time.Now(), false)
		return !status.blocked()
	}
}

// Token-count endpoints are metadata, not missing inference usage. They often
// run before the first actual generation in a client session.
func freeUsagePost(path string) bool {
	path = strings.TrimSuffix(path, "/")
	return strings.HasSuffix(path, "/messages/count_tokens") || strings.HasSuffix(path, ":countTokens") ||
		strings.HasSuffix(path, "/responses/input_tokens") || strings.HasSuffix(path, "/moderations")
}

// Refuse a known unmetered operation before dispatch instead of letting one
// companion route or unsupported modality pause the whole provider.
func spendMetered(r activeRoute, method, path string, upgrade bool) bool {
	if upgrade {
		return r.Usage == "auto" && strings.HasSuffix(path, "/responses")
	}
	if method == http.MethodPost {
		if freeUsagePost(path) {
			return true
		}
		for _, suffix := range []string{"/embeddings", "/images/generations", "/images/edits", "/images/variations", "/audio/transcriptions", "/audio/speech", "/audio/translations"} {
			if strings.HasSuffix(strings.TrimSuffix(path, "/"), suffix) {
				return false
			}
		}
	}
	return r.Usage == "auto"
}
