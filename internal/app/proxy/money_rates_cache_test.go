package proxy

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func fixtureRateSettings(input int64) MoneySettings {
	rate := testMoneyRate()
	rate.Input = moneyPtr(input)
	return MoneySettings{Timezone: "Australia/Sydney", Rates: []MoneyRate{rate}}
}

func finalizeFixturePrice(s *Service) *Money {
	r := Route{Name: "fixture", Billing: "pay_as_you_go", Upstream: "https://example.test/v1"}
	usage := usagetap.Usage{Model: "exact", Input: 1000, Source: usagetap.Reported, Turns: 1}
	rec := Record{
		Route: r.Name, Started: time.Now().UnixMilli(), Status: 200, Outcome: "complete",
		Usage: &ObservedUsage{Protocol: usagetap.ChatCompletions, Usage: usage},
	}
	s.finalizeMoney(&rec, r)
	return rec.Money
}

func assertFixturePrice(t *testing.T, s *Service, want int64) *Money {
	t.Helper()
	m := finalizeFixturePrice(s)
	if m == nil || m.Kind != "estimated" || m.Rate == nil || m.Amount == nil || *m.Amount != want {
		t.Fatalf("got %+v, want estimated %d", m, want)
	}
	return m
}

func newRateFixture(t *testing.T) (*Service, func(int64)) {
	t.Helper()
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	return s, func(input int64) {
		t.Helper()
		webtest.Status(t, adminRequest(s, "PUT", "money", fixtureRateSettings(input), cookie, csrf), 200, "PUT money")
	}
}

func TestFinalizeMoneyRatesFollowCommittedEdits(t *testing.T) {
	s, save := newRateFixture(t)
	save(1_000_000)
	first := assertFixturePrice(t, s, 1000)
	// Neither frozen records nor general settings consumers own the cached rates.
	*first.Rate.Input = 9_999_000_000
	general, err := s.currentMoneySettings(t.Context())
	must.NoErr(t, err)
	*general.Rates[0].Input = 8_888_000_000
	general.Rates[0].Model = "mutated"
	assertFixturePrice(t, s, 1000)
	save(2_000_000)
	assertFixturePrice(t, s, 2000)

	// An external writer doesn't publish a new config snapshot. See its new
	// price on the first read after commit, but not during the transaction.
	db, err := sql.Open("sqlite", filepath.Join(s.opts.StateDir, "proxy.db"))
	must.NoErr(t, err)
	defer db.Close()
	tx, err := db.Begin()
	must.NoErr(t, err)
	defer tx.Rollback()
	must.NoErr(t, must.ErrOf(tx.Exec(`UPDATE money_settings SET data=json_set(data,'$.rates[0].input_micros_per_million',3000000)`)))
	assertFixturePrice(t, s, 2000)
	must.NoErr(t, tx.Commit())
	assertFixturePrice(t, s, 3000)
}

func TestFinalizeMoneyRatesRejectInvalidSettingsAfterPriming(t *testing.T) {
	s := testService(t)
	raw, err := json.Marshal(fixtureRateSettings(1_000_000))
	must.NoErr(t, err)
	restore := func() {
		t.Helper()
		execProxySQL(t, s.store, "INSERT OR REPLACE INTO money_settings(id,data) VALUES(1,?)", string(raw))
		assertFixturePrice(t, s, 1000)
	}
	restore()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if rates, err := s.store.loadMoneyRates(ctx); !errors.Is(err, context.Canceled) || rates != nil {
		t.Fatalf("canceled lookup returned %+v, %v", rates, err)
	}
	for _, query := range []string{
		`UPDATE money_settings SET data='{'`,
		`UPDATE money_settings SET data=json_set(data,'$.timezone','No/Such_Zone')`,
		`UPDATE money_settings SET data=json_set(data,'$.budget',json('{"currency":"USD","limit_micros":-1}'))`,
		`UPDATE money_settings SET data=json_insert(data,'$.rates[#]',json_extract(data,'$.rates[0]'))`,
		`UPDATE money_settings SET data=json_set(data,'$.rates[0].input_micros_per_million',-1)`,
		`DELETE FROM money_settings`,
	} {
		execProxySQL(t, s.store, query)
		if m := finalizeFixturePrice(s); m == nil || m.Kind != "unmeasured" || m.Amount != nil || !strings.Contains(m.Reason, "Price settings unavailable") {
			t.Fatalf("%s: used stale rates: %+v", query, m)
		}
		restore()
	}
}

func TestFinalizeMoneyRatesFollowFileReload(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	execProxySQL(t, s.store, `DELETE FROM money_settings`)
	s.opts.ConfigFile = filepath.Join(t.TempDir(), "proxy.yaml")
	for _, input := range []int64{5_000_000, 7_000_000} {
		raw, err := yaml.Marshal(Config{Routes: []Route{}, Money: fixtureRateSettings(input)})
		must.NoErr(t, err)
		must.NoErr(t, os.WriteFile(s.opts.ConfigFile, raw, 0o600))
		webtest.Status(t, adminRequest(s, "POST", "reload", nil, cookie, csrf), 200, "reload")
		assertFixturePrice(t, s, input/1000)
	}
}

func TestFinalizeMoneyRatesConcurrentReadsAndUpdates(t *testing.T) {
	s, save := newRateFixture(t)
	save(1_000_000)
	var readers sync.WaitGroup
	defer readers.Wait()
	for range 6 {
		readers.Go(func() {
			for range 20 {
				m := finalizeFixturePrice(s)
				if m == nil || m.Amount == nil || (*m.Amount != 1000 && *m.Amount != 2000) {
					t.Errorf("unexpected concurrent price: %+v", m)
					return
				}
			}
		})
	}
	save(2_000_000)
	assertFixturePrice(t, s, 2000)
}
