package proxy

import (
	"context"
	"database/sql"
	"log"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/costs"
	"github.com/term-llm/term-llm/internal/app/proxy/moneytimeline"
)

// A spendScan owns a pinned SQLite snapshot and only the counters being
// rebuilt. A subsequent edit can replace any of them without an old scan
// ever publishing into its replacement.
type spendScan struct {
	tx          *sql.Tx
	cut         time.Time
	first, last int64 // distinct calendar starts: this month and/or today
	counters    map[string]*costs.SpendCounter
	aliases     spendAliases
}

// BEGIN alone does not pin a SQLite WAL snapshot. Read the rename history
// before releasing the finish barrier, even when there are no renames.
func (s *store) beginSpendScan(ctx context.Context, counters map[string]*costs.SpendCounter) (*spendScan, error) {
	tx, err := s.spendDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	aliases, err := readSpendAliases(ctx, tx)
	if err != nil {
		tx.Rollback()
		return nil, err
	}
	cut := time.Now()
	scan := &spendScan{tx: tx, cut: cut, first: cut.UnixMilli(), counters: counters, aliases: aliases}
	for _, c := range counters {
		start := c.BeginSeed(cut)
		scan.first = min(scan.first, start)
		scan.last = max(scan.last, start)
	}
	return scan, nil
}

func readSpendAliases(ctx context.Context, tx *sql.Tx) (spendAliases, error) {
	rows, err := tx.QueryContext(ctx, "SELECT previous,through_revision,provider FROM spend_renames ORDER BY previous,through_revision")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	aliases := spendAliases{}
	for rows.Next() {
		var name string
		var r spendRename
		if err := rows.Scan(&name, &r.through, &r.provider); err != nil {
			return nil, err
		}
		aliases[name] = append(aliases[name], r)
	}
	return aliases, rows.Err()
}

func (scan *spendScan) run(ctx context.Context, config Config) (err error) {
	defer scan.tx.Rollback()
	defer func() {
		for _, c := range scan.counters {
			c.EndSeed(err)
		}
	}()
	legacy := map[string]string{}
	for _, r := range config.Routes {
		legacy[r.Name] = r.Provider
	}
	visit := func(started int64, id string, revision int64, caller string, amount moneytimeline.SpendEvidence) {
		owner := scan.aliases.owner(id, revision)
		if revision == 0 && owner == id && legacy[id] != "" {
			owner = legacy[id]
		}
		if c := scan.counters[owner]; c != nil {
			c.Add(scan.cut, started, caller, amount)
		}
	}
	// A calendar midnight can fall inside a UTC slot. Split there so a daily
	// counter never receives yesterday's spend from a monthly aggregate.
	from := scan.first
	if scan.last > from && scan.last%moneytimeline.SlotMillis != 0 {
		if err := moneytimeline.ReadSpend(ctx, scan.tx, from, scan.last-1, visit); err != nil {
			return err
		}
		from = scan.last
	}
	return moneytimeline.ReadSpend(ctx, scan.tx, from, scan.cut.UnixMilli(), visit)
}

// Startup is single-threaded. Restore the counters after money recovery and
// before publishing the service to any callers.
func (s *Service) initializeSpending() {
	if finish := s.prepareSpendingLocked(nil); finish != nil {
		finish()
	}
}

// Called at the configuration cutover under s.mu. Only pinning the snapshot
// requires the ledger barrier; do not run the returned scan under either lock.
func (s *Service) prepareSpendingLocked(previous *snapshot) func() {
	cfg := s.snap.config
	now := time.Now()
	loc := s.snap.billingLocation
	active := map[string]*costs.SpendCounter{}
	fresh := map[string]*costs.SpendCounter{}
	for id, p := range cfg.Providers {
		limit := p.SpendLimit
		if limit == nil {
			continue
		}
		if c := s.spending.active[id]; c != nil {
			status := c.Status(now, false)
			// Edits share the immutable limit object. Retry unavailable history on
			// an explicit re-save, not on every unrelated settings change.
			retry := status.Unavailable && previous != nil && previous.config.Providers[id].SpendLimit != limit
			if !retry && status.Period == limit.Period && status.Timezone == loc.String() {
				active[id] = c
				continue
			}
		}
		active[id] = costs.NewSpendCounter(limit.Period, loc, now)
		fresh[id] = active[id]
	}
	if len(fresh) == 0 && len(active) == len(s.spending.active) {
		return nil
	}
	s.spending.ledgerMu.Lock()
	defer s.spending.ledgerMu.Unlock()
	s.spending.active = active
	s.spending.hasLimits.Store(len(active) > 0)
	if len(fresh) == 0 {
		return nil
	}
	// A series of overlapping config edits must never queue for an occupied
	// reader under both locks. Fail closed, like any other unavailable snapshot.
	select {
	case s.store.spendRebuilds <- struct{}{}:
	default:
		pauseSpending(fresh)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	release := func() { cancel(); <-s.store.spendRebuilds }
	scan, err := s.store.beginSpendScan(ctx, fresh)
	if err != nil {
		release()
		pauseSpending(fresh)
		return nil
	}
	// Preserve the last good aliases if a different provider's snapshot fails.
	s.spending.spendAliases = scan.aliases
	return func() {
		defer release()
		if err := scan.run(ctx, cfg); err != nil {
			log.Print("proxy: spending history unavailable; pausing affected providers")
		}
	}
}

func pauseSpending(fresh map[string]*costs.SpendCounter) {
	log.Print("proxy: spending snapshot unavailable; pausing affected providers")
	for _, c := range fresh {
		c.Fail()
	}
}
