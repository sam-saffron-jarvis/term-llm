package moneytimeline

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
)

type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type bounds struct{ from, through int64 } // inclusive milliseconds

func slotFor(ms int64) int64 { return ms / SlotMillis }

func slotBounds(slot int64) bounds {
	first, last := slot*SlotMillis, (slot+1)*SlotMillis-1
	if slot <= 0 {
		first -= SlotMillis - 1
	}
	if slot < 0 {
		last = slot * SlotMillis
	}
	return bounds{first, last}
}

type rawRow struct {
	ms                int64
	id, caller, route string
	rec               MoneyRecord
	corrupt           bool
}

func rawRows(ctx context.Context, q querier, b bounds, visit func(rawRow) error) error {
	rows, err := q.QueryContext(ctx, `SELECT started,request_id,caller,route,data`+edgeRawFrom+` ORDER BY started,request_id`, b.from, b.through)
	if err != nil {
		return err
	}
	return consumeRaw(rows, visit)
}

func consumeRaw(rows *sql.Rows, visit func(rawRow) error) error {
	defer rows.Close()
	for rows.Next() {
		var r rawRow
		var data []byte
		if err := rows.Scan(&r.ms, &r.id, &r.caller, &r.route, &data); err != nil {
			return err
		}
		if json.Unmarshal(data, &r.rec) != nil {
			r.corrupt = true
			r.rec.Money = pricing.Money{Kind: "unmeasured", Billing: "unspecified"}
		}
		if err := visit(r); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Scope is an intersection of exact group identities. Empty strings are valid keys.
type Scope map[string]string

type identity struct{ client, provider, model string }

func (r rawRow) identity() (identity, string) {
	client, label := GroupIdentity(r.rec, r.caller, r.route, "client")
	provider, _ := GroupIdentity(r.rec, r.caller, r.route, "provider")
	model, _ := GroupIdentity(r.rec, r.caller, r.route, "model")
	return identity{client, provider, model}, label
}

func (r rawRow) matches(scope Scope) bool {
	for group, want := range scope {
		if key, _ := GroupIdentity(r.rec, r.caller, r.route, group); key != want {
			return false
		}
	}
	return true
}

type firstRow struct {
	ms int64
	id string
}

func (a *Aggregate) setLabel(label string, row firstRow) {
	if a.Label == "" || row.ms < a.first.ms || row.ms == a.first.ms && cmp.Compare(row.id, a.first.id) < 0 {
		a.Label, a.first = label, row
	}
}
