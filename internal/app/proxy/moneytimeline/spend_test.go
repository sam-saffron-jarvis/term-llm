package moneytimeline

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
)

func TestSpendFor(t *testing.T) {
	unpriced := SpendEvidence{Unpriced: 1}
	for _, tc := range []struct {
		kind   string
		marked bool
		want   SpendEvidence
	}{
		{"", false, SpendEvidence{Unavailable: true}},
		{"charged", false, SpendEvidence{Micros: 7}},
		{"estimated", false, SpendEvidence{Micros: 7}},
		{"estimated_floor", false, SpendEvidence{Micros: 7}},
		{"no_charge_expected", true, SpendEvidence{}},
		{"unmeasured", false, SpendEvidence{}},
		{"unmeasured", true, unpriced},
		{"unknown", false, unpriced},
	} {
		row := fixtureMoney(6)
		row.Money.Kind = tc.kind
		row.Unmetered = tc.marked
		if got := SpendFor(row); got != tc.want {
			t.Errorf("%q marked=%t: got %+v want %+v", tc.kind, tc.marked, got, tc.want)
		}
	}
	if got := SpendFor(fixtureMoney(1)); got != (SpendEvidence{}) {
		t.Errorf("plan contributed %+v", got)
	}
	for _, edit := range []func(*pricing.Money){
		func(m *pricing.Money) { m.Amount = nil },
		func(m *pricing.Money) { *m.Amount = -1 },
		func(m *pricing.Money) { m.Currency = "EUR" },
		func(m *pricing.Money) { m.Source = "" },
		func(m *pricing.Money) { m.AsOf = "invalid" },
	} {
		row := fixtureMoney(6)
		edit(&row.Money)
		if got := SpendFor(row); got != unpriced {
			t.Errorf("%+v: got %+v", row.Money, got)
		}
	}
	row := fixtureMoney(6)
	*row.Money.Amount = pricing.MaxMoneyMicros + 1
	if got := SpendFor(row); got != (SpendEvidence{Micros: pricing.MaxMoneyMicros, Unavailable: true}) {
		t.Errorf("overflow: %+v", got)
	}
}

type spendAt struct {
	ms int64
	spendKey
}

func readSpendTest(t *testing.T, db *sql.DB, from, through int64) map[spendAt]SpendEvidence {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	got := map[spendAt]SpendEvidence{}
	err = ReadSpend(t.Context(), tx, from, through, func(ms int64, p string, rev int64, c string, a SpendEvidence) {
		key := spendAt{ms, spendKey{p, rev, c}}
		if _, dup := got[key]; dup {
			t.Errorf("duplicate evidence at %+v", key)
		}
		got[key] = a
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestReadSpendSnapshot(t *testing.T) {
	db := rollupFixture(t)
	const start = 100 * SlotMillis
	const end = start + SlotMillis
	row := fixtureMoney(6)
	row.ProviderID = "configured"
	row.Revision = 4
	put := func(ms int64, caller string) {
		data, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		execRollup(t, db, `INSERT INTO money_history VALUES(?,?,?,'route',?)`, ms, ms, caller, string(data))
	}
	put(start-2, "excluded")
	put(start-1, "left")
	put(start+1, "a")
	put(start+2, "a")
	put(start+3, "b")
	put(end, "right")
	put(end+1, "excluded")
	row.Revision = 5
	put(start+4, "a")
	row.ProviderID = ""
	row.Money.Currency = "EUR"
	put(start+5, "a")
	execRollup(t, db, `INSERT INTO money_history VALUES('bad',?,'c','route','{"provider_id":"wrong","revision":19,"Money":{"kind":"charged","amount_micros":"bad"}}'),('missing',?,'d','route','{}')`, start+6, start+7)
	a := spendKey{"configured", 4, "a"}
	want := map[spendAt]SpendEvidence{
		{start - 1, spendKey{"configured", 4, "left"}}: {Micros: 7},
		{start + 1, a}: {Micros: 7},
		{start + 2, a}: {Micros: 7},
		{start + 3, spendKey{"configured", 4, "b"}}: {Micros: 7},
		{start + 4, spendKey{"configured", 5, "a"}}: {Micros: 7},
		{start + 5, spendKey{"route", 5, "a"}}:      {Unpriced: 1},
		{start + 6, spendKey{"route", 0, "c"}}:      {Unavailable: true},
		{start + 7, spendKey{"route", 0, "d"}}:      {Unavailable: true},
		{end, spendKey{"configured", 4, "right"}}:   {Micros: 7},
	}
	check := func(from, through int64, want map[spendAt]SpendEvidence) {
		t.Helper()
		if got := readSpendTest(t, db, from, through); !maps.Equal(got, want) {
			t.Fatalf("got %+v want %+v", got, want)
		}
	}
	check(start-1, end, want)
	warmAll(t, db)
	check(start+2, start+2, map[spendAt]SpendEvidence{{start + 2, a}: {Micros: 7}})
	clean := map[spendAt]SpendEvidence{}
	for k, v := range want {
		if k.ms > start && k.ms < end {
			k.ms = start
		}
		v.Micros += clean[k].Micros
		clean[k] = v
	}
	check(start-1, end, clean)
	execRollup(t, db, `DELETE FROM money_history WHERE started=?`, start+1)
	delete(want, spendAt{start + 1, a})
	check(start-1, end, want)
	// Include a clean full slot alongside the dirty one.
	mixed := maps.Clone(want)
	mixed[spendAt{end, spendKey{"configured", 4, "excluded"}}] = SpendEvidence{Micros: 7}
	check(start-1, end+SlotMillis-1, mixed)
	stale := stageTestSlot(t, db)
	execRollup(t, db, `DELETE FROM money_history WHERE started=?`, start+2)
	persistTestSlot(t, db, stale)
	delete(want, spendAt{start + 2, a})
	check(start-1, end, want)
	warmAll(t, db)
	delete(clean, spendAt{start, a})
	check(start-1, end, clean)
	// Entirely clean intervals don't even prepare statements against history or timeline data.
	execRollup(t, db, `DROP TABLE money_history; DROP TABLE money_rollup;`)
	maps.DeleteFunc(clean, func(k spendAt, _ SpendEvidence) bool { return k.ms != start })
	check(start, end-1, clean)
}

func TestSpendChunkReplacementAndOverflow(t *testing.T) {
	db := rollupFixture(t)
	const start = 100 * SlotMillis
	row := fixtureMoney(6)
	*row.Money.Amount = pricing.MaxMoneyMicros
	data, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2*writeChunk + 2 {
		execRollup(t, db, `INSERT INTO money_history VALUES(?,?,?,'route',?)`, i, start, fmt.Sprint(i%(2*writeChunk+1)), string(data))
	}
	warmAll(t, db)
	got := readSpendTest(t, db, start, start+SlotMillis-1)
	if len(got) != 2*writeChunk+1 || got[spendAt{start, spendKey{"route", 0, "0"}}] != (SpendEvidence{Micros: pricing.MaxMoneyMicros, Unavailable: true}) {
		t.Fatalf("unexpected slot: %+v", got)
	}
	execRollup(t, db, `DELETE FROM money_history`)
	warmAll(t, db)
	if got := readSpendTest(t, db, start, start+SlotMillis-1); len(got) != 0 {
		t.Fatalf("stale spend: %+v", got)
	}
}

func TestSeedSpendV17(t *testing.T) {
	db := rollupFixture(t)
	now := time.Now().UTC()
	for i, days := range []int{1, 32, 34} {
		insertRollup(t, db, fmt.Sprint(i), now.AddDate(0, 0, -days).UnixMilli(), 6)
		stage, err := StageSlot(t.Context(), db, now)
		if err != nil || stage == nil {
			t.Fatalf("stage: %v, %v", stage, err)
		}
		persistTestSlot(t, db, stage)
	}
	execRollup(t, db, `DELETE FROM spend_rollup; INSERT INTO money_rollup_dirty VALUES(?,x'01')`, slotFor(now.AddDate(0, 0, -1).UnixMilli()))
	execRollup(t, db, SeedSpendV17)
	var count, unchanged int
	if err := db.QueryRow(`SELECT count(*),count(*) FILTER (WHERE revision=x'01') FROM money_rollup_dirty`).Scan(&count, &unchanged); err != nil {
		t.Fatal(err)
	}
	if count != 2 || unchanged != 1 {
		t.Fatalf("dirty=%d unchanged=%d", count, unchanged)
	}
}
