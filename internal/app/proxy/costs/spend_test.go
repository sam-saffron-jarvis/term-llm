package costs

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/moneytimeline"
	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func spendEvidence(amount int64) moneytimeline.MoneyRecord {
	return moneytimeline.MoneyRecord{Money: pricing.Money{Kind: "estimated", Billing: "pay_as_you_go", Amount: &amount, Currency: "USD", Source: "fixture", AsOf: "2026-01-01"}}
}

func TestSpendPeriodResets(t *testing.T) {
	loc, err := time.LoadLocation("Australia/Sydney")
	must.NoErr(t, err)
	for _, tc := range []struct {
		period, start, reset string
	}{
		{"day", "2026-04-05", "2026-04-06"}, // 25 hours
		{"day", "2026-10-04", "2026-10-05"}, // 23 hours
		{"month", "2028-02-01", "2028-03-01"},
		{"month", "2026-12-01", "2027-01-01"},
	} {
		t.Run(tc.start, func(t *testing.T) {
			start, _ := time.ParseInLocation(time.DateOnly, tc.start, loc)
			reset, _ := time.ParseInLocation(time.DateOnly, tc.reset, loc)
			now := reset.Add(-time.Millisecond)
			c := NewSpendCounter(tc.period, loc, now.UTC())
			c.Record(now, start.UnixMilli()-1, "before", spendEvidence(4))
			c.Record(now, start.UnixMilli(), "first", spendEvidence(5))
			c.Record(now, now.UnixMilli(), "last", spendEvidence(6))
			status := c.Status(now, true)
			if !status.ResetsAt.Equal(reset) || status.Timezone != loc.String() || status.SpentMicros != 11 || len(status.Clients) != 2 {
				t.Fatalf("wrong period: %+v", status)
			}
			c.Fail()
			c.Record(reset, now.UnixMilli(), "late", spendEvidence(88))
			c.Record(reset, reset.UnixMilli(), "first", spendEvidence(7))
			status = c.Status(reset, true)
			if status.Unavailable || status.SpentMicros != 7 || len(status.Clients) != 1 || !status.ResetsAt.After(reset) {
				t.Fatalf("bad rollover: %+v", status)
			}
		})
	}
}

func TestSpendCounterConcurrentCompletions(t *testing.T) {
	now := time.Now()
	c := NewSpendCounter("month", time.UTC, now)
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Go(func() {
			c.Record(now, now.UnixMilli(), "client", spendEvidence(101))
			status := c.Status(now, true)
			if status.Clients["client"] != status.SpentMicros {
				t.Error("torn snapshot")
			}
			delete(status.Clients, "client")
		})
	}
	wg.Wait()
	if status := c.Status(now, false); status.SpentMicros != 10_100 || status.Clients != nil {
		t.Fatalf("hot path status: %+v", status)
	}
}

func TestSpendEvidence(t *testing.T) {
	now := time.Now()
	c := NewSpendCounter("day", time.UTC, now)
	for _, kind := range []string{"no_charge_expected", "unmeasured", "unpriced", "charged", "estimated", "estimated_floor"} {
		row := spendEvidence(10)
		row.Money.Kind = kind
		c.Record(now, now.UnixMilli(), "client", row)
	}
	eur := spendEvidence(99)
	eur.Money.Currency = "EUR"
	c.Record(now, now.UnixMilli(), "client", eur)
	plan := spendEvidence(15)
	plan.Money.Billing = "plan"
	c.Record(now, now.UnixMilli(), "client", plan)
	if status := c.Status(now, true); status.SpentMicros != 30 || status.Unpriced != 2 || status.Unavailable {
		t.Fatalf("wrong costs: %+v", status)
	}
	c.Record(now, now.UnixMilli(), "client", spendEvidence(pricing.MaxMoneyMicros))
	if !c.Status(now, false).Unavailable {
		t.Fatal("overflow must pause admission")
	}
}

func TestSpendResetAtSkippedMidnight(t *testing.T) {
	loc, err := time.LoadLocation("America/Sao_Paulo")
	must.NoErr(t, err)
	now := time.Date(2018, 11, 3, 23, 30, 0, 0, loc)
	reset := time.Date(2018, 11, 4, 1, 0, 0, 0, loc)
	c := NewSpendCounter("day", loc, now)
	c.Record(now, now.UnixMilli(), "client", spendEvidence(1))
	if s := c.Status(now, false); s.SpentMicros != 1 || !s.ResetsAt.Equal(reset) {
		t.Fatalf("reset too early: %+v", s)
	}
	if s := c.Status(reset, false); s.SpentMicros != 0 || s.ResetsAt.Hour() != 0 {
		t.Fatalf("reset drifted: %+v", s)
	}
}

func TestSpendSeedAcrossCalendarReset(t *testing.T) {
	now := time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)
	c := NewSpendCounter("day", time.UTC, now)
	c.BeginSeed(now)
	if !c.Status(now, false).Unavailable {
		t.Fatal("allowed admission before seeding")
	}
	next := now.Add(time.Second)
	c.Record(next, next.UnixMilli(), "new", spendEvidence(7))
	c.Add(now, now.UnixMilli(), "old", moneytimeline.SpendEvidence{Micros: 25, Unpriced: 4})
	c.EndSeed(context.Canceled)
	if s := c.Status(next, true); s.Unavailable || s.Unpriced != 0 || s.SpentMicros != 7 || len(s.Clients) != 1 {
		t.Fatalf("late scan changed the next period: %+v", s)
	}
}
