package moneytimeline

import (
	"fmt"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func New(now time.Time, loc *time.Location, period string) (Response, error) {
	return (Selection{Range: period}).Calendar(now, loc)
}

func TestPreviousWindowMatchesElapsedSpan(t *testing.T) {
	loc, err := time.LoadLocation("Australia/Sydney")
	must.NoErr(t, err)
	at := func(month time.Month, day, hour, minute int) time.Time {
		return time.Date(2026, month, day, hour, minute, 0, 0, loc)
	}
	now := at(time.November, 20, 14, 30)
	for _, tc := range []struct {
		period    string
		wantStart time.Time
		wantEnd   time.Time
	}{
		{"today", at(time.November, 19, 0, 0), at(time.November, 19, 14, 30)},
		{"7d", at(time.November, 7, 0, 0), at(time.November, 13, 14, 30)},
		// The prior period crosses the October DST change, so the elapsed
		// span ends an hour later by the wall clock.
		{"30d", at(time.September, 22, 0, 0), at(time.October, 21, 15, 30)},
	} {
		t.Run(tc.period, func(t *testing.T) {
			chart, err := New(now, loc, tc.period)
			must.NoErr(t, err)
			start, end := chart.PreviousWindow()
			if !start.Equal(tc.wantStart) || !end.Equal(tc.wantEnd) || end.Sub(start) != now.Sub(chart.Start) {
				t.Fatalf("previous window %v–%v, want %v–%v", start, end, tc.wantStart, tc.wantEnd)
			}
		})
	}
}

func TestTodayDSTBucketLabelsAndPriorEnd(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	must.NoErr(t, err)
	at := func(month time.Month, day, hour, minute int) time.Time {
		return time.Date(2026, month, day, hour, minute, 0, 0, loc)
	}
	for _, tc := range []struct {
		name     string
		now      time.Time
		buckets  int
		labels   [2]string // Buckets after the midnight bucket.
		priorEnd time.Time
	}{
		{"spring forward", at(time.March, 8, 23, 30), 23,
			[2]string{"2026-03-08 01:00 -0500", "2026-03-08 03:00 -0400"}, at(time.March, 7, 22, 30)},
		{"fall back capped at current start", at(time.November, 1, 23, 30), 25,
			[2]string{"2026-11-01 01:00 -0400", "2026-11-01 01:00 -0500"}, at(time.November, 1, 0, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chart, err := New(tc.now, loc, "today")
			must.NoErr(t, err)
			if len(chart.Buckets) != tc.buckets || chart.Buckets[1].Label != tc.labels[0] || chart.Buckets[2].Label != tc.labels[1] {
				t.Fatalf("unexpected hourly buckets: %+v", chart.Buckets)
			}
			for i, b := range chart.Buckets {
				if i > 0 && !b.Start.Equal(chart.Buckets[i-1].End) {
					t.Fatalf("bucket %d starts at %v, want %v", i, b.Start, chart.Buckets[i-1].End)
				}
			}
			_, end := chart.PreviousWindow()
			if !end.Equal(tc.priorEnd) {
				t.Fatalf("prior end %v, want %v", end, tc.priorEnd)
			}
		})
	}
}

func TestReadIncludesCurrentEnd(t *testing.T) {
	start := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	now := start.Add(2 * time.Hour)
	chart, err := New(now, time.UTC, "today")
	must.NoErr(t, err)
	if len(chart.Buckets) != 2 {
		t.Fatalf("unexpected buckets at an exact hour: %+v", chart.Buckets)
	}
	db := rollupFixture(t)
	for i, at := range []time.Time{
		start.Add(-time.Millisecond),                   // before the chart
		start, start.Add(time.Hour - time.Millisecond), // first hour
		start.Add(time.Hour), now.Add(-time.Millisecond), now, // second hour, with its end
		now.Add(time.Millisecond), // after the chart
	} {
		insertRollup(t, db, fmt.Sprint(i), at.UnixMilli(), 2) // a request without known tokens
	}
	got, err := Read(t.Context(), db, chart, "total", nil)
	must.NoErr(t, err)
	if first, second := got.Buckets[0].Series[0].UnknownTokens, got.Buckets[1].Series[0].UnknownTokens; first != 2 || second != 3 {
		t.Fatalf("requests per bucket = %d, %d; want 2, 3", first, second)
	}
}

func TestCustomCalendarSkipsNonexistentMidnight(t *testing.T) {
	loc, err := time.LoadLocation("America/Sao_Paulo")
	must.NoErr(t, err)
	sel := Selection{Range: "custom", From: "2018-11-03", To: "2018-11-05"}
	chart, err := sel.Calendar(time.Date(2018, 11, 6, 12, 0, 0, 0, loc), loc)
	must.NoErr(t, err)
	if len(chart.Buckets) != 3 || chart.Buckets[1].Label != "2018-11-04" || chart.Buckets[1].Start.Hour() != 1 || chart.Buckets[2].Start.Hour() != 0 {
		t.Fatalf("midnight DST gap drifted: %+v", chart.Buckets)
	}
}
