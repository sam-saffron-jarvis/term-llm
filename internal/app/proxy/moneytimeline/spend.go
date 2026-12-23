package moneytimeline

import (
	"cmp"
	"context"
	"database/sql"
	"strings"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
)

// SpendSchemaV17 shares the timeline's slot revisions and invalidation triggers.
const SpendSchemaV17 = `
CREATE TABLE spend_rollup (
 slot INTEGER NOT NULL, owner TEXT NOT NULL, revision INTEGER NOT NULL, caller TEXT NOT NULL,
 micros INTEGER NOT NULL, unpriced INTEGER NOT NULL, unavailable INTEGER NOT NULL,
 PRIMARY KEY(slot, owner, revision, caller)
) WITHOUT ROWID;
`

// SeedSpendV17 invalidates recent pre-upgrade slots once, using the narrow
// timeline totals projection. Existing staged revisions must not be replaced.
const SeedSpendV17 = `
INSERT OR IGNORE INTO money_rollup_dirty(slot, revision)
 SELECT slot, randomblob(16) FROM money_rollup
 WHERE projection=1 AND slot >= unixepoch('now','-33 days')/900
 GROUP BY slot;
`

// SpendEvidence is frozen PAYG USD spending and its coverage, independent of
// timeline estimates for plans and token counts.
type SpendEvidence struct {
	Micros      int64
	Unpriced    int
	Unavailable bool
}

// SpendFor validates one history record without consulting current prices.
func SpendFor(row MoneyRecord) SpendEvidence {
	m := row.Money
	if m.Kind == "" {
		return SpendEvidence{Unavailable: true}
	}
	if m.Billing != "pay_as_you_go" || m.Kind == "no_charge_expected" {
		return SpendEvidence{}
	}
	switch m.Kind {
	case "charged", "estimated", "estimated_floor":
		if m.Currency != "USD" || m.Amount == nil || *m.Amount < 0 || !pricing.ValidMoneyMetadata(m.Currency, m.Source, m.AsOf) {
			return SpendEvidence{Unpriced: 1}
		}
		return SpendEvidence{Micros: min(*m.Amount, pricing.MaxMoneyMicros), Unavailable: *m.Amount > pricing.MaxMoneyMicros}
	case "unmeasured":
		// Only completed billable calls carry the explicit unmetered marker.
		if !row.Unmetered {
			return SpendEvidence{}
		}
	}
	return SpendEvidence{Unpriced: 1}
}

type spendKey struct {
	owner    string
	revision int64
	caller   string
}

type spendUnit struct {
	spendKey
	SpendEvidence
}

func (r rawRow) spendUnit() spendUnit {
	if r.corrupt {
		// A failed decode may have populated an arbitrary subset of the fields.
		return spendUnit{spendKey{r.route, 0, r.caller}, SpendEvidence{Unavailable: true}}
	}
	return spendUnit{spendKey{cmp.Or(r.rec.ProviderID, r.route), r.rec.Revision, r.caller}, SpendFor(r.rec)}
}

type spendGroups map[spendKey]SpendEvidence

func (g spendGroups) add(u spendUnit) {
	if u.SpendEvidence == (SpendEvidence{}) {
		return
	}
	a := g[u.spendKey]
	a.Unpriced += u.Unpriced
	a.Unavailable = a.Unavailable || u.Unavailable
	if u.Micros > pricing.MaxMoneyMicros-a.Micros {
		a.Micros = pricing.MaxMoneyMicros
		a.Unavailable = true
	} else {
		a.Micros += u.Micros
	}
	g[u.spendKey] = a
}

func (w *StagedSlot) spendChunk(offset int) (string, []any) {
	if offset >= len(w.spend) {
		return "", nil
	}
	units := w.spend[offset:min(offset+writeChunk, len(w.spend))]
	args := make([]any, 0, len(units)*7)
	for _, u := range units {
		args = append(args, w.slot, u.owner, u.revision, u.caller, u.Micros, u.Unpriced, u.Unavailable)
	}
	return `INSERT INTO spend_rollup VALUES ` + strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?,?),", len(units)), ","), args
}

// ReadSpend visits evidence in an inclusive millisecond window on the caller's
// snapshot. Complete clean slots report their start; edges and dirty slots
// report exact request times. The caller resolves historical owner renames.
func ReadSpend(ctx context.Context, tx *sql.Tx, from, through int64, visit func(started int64, provider string, revision int64, caller string, amount SpendEvidence)) error {
	w := planWindow(bounds{from, through})
	raw := func(source string, first, last int64) error {
		// Use the same decoder as staging: a malformed snapshot must not become
		// valid spending evidence simply because its slot is still dirty.
		rows, err := tx.QueryContext(ctx, `SELECT started,request_id,caller,route,data`+source, first, last)
		if err != nil {
			return err
		}
		return consumeRaw(rows, func(r rawRow) error {
			u := r.spendUnit()
			if u.SpendEvidence != (SpendEvidence{}) {
				visit(r.ms, u.owner, u.revision, u.caller, u.SpendEvidence)
			}
			return nil
		})
	}
	for _, edge := range w.edges[:w.nEdges] {
		if err := raw(edgeRawFrom, edge.from, edge.through); err != nil {
			return err
		}
	}
	if w.first > w.last {
		return nil
	}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM money_rollup_dirty WHERE slot BETWEEN ? AND ?)`, w.first, w.last).Scan(&w.dirty); err != nil {
		return err
	}
	query := `SELECT slot,owner,revision,caller,micros,unpriced,unavailable FROM spend_rollup s WHERE slot BETWEEN ? AND ?`
	if w.dirty {
		if err := raw(dirtyRawFrom, w.first, w.last); err != nil {
			return err
		}
		query += ` AND NOT EXISTS (SELECT 1 FROM money_rollup_dirty d WHERE d.slot=s.slot)`
	}
	rows, err := tx.QueryContext(ctx, query, w.first, w.last)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var slot int64
		var u spendUnit
		if err := rows.Scan(&slot, &u.owner, &u.revision, &u.caller, &u.Micros, &u.Unpriced, &u.Unavailable); err != nil {
			return err
		}
		visit(slotBounds(slot).from, u.owner, u.revision, u.caller, u.SpendEvidence)
	}
	return rows.Err()
}
