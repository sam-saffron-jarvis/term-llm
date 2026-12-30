package usage

import (
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestLocalDateRangeMatchesAggregateDaily(t *testing.T) {
	sydney := time.FixedZone("AEDT", 11*3600)
	newYork := time.FixedZone("EST", -5*3600)

	tests := []struct {
		name     string
		loc      *time.Location
		dateFlag string
		wantDate string
		included []string
		excluded []string
	}{
		{
			name:     "positive offset morning and UTC instant",
			loc:      sydney,
			dateFlag: "20261230",
			wantDate: "2026-12-30",
			included: []string{
				"2026-12-30T08:00:00+11:00",
				"2026-12-29T21:00:00Z", // same instant as 08:00+11:00
				"2026-12-30T23:59:59.500+11:00",
			},
			excluded: []string{
				"2026-12-29T23:59:59.999999999+11:00",
				"2026-12-31T00:00:00+11:00",
			},
		},
		{
			name:     "negative offset evening and final subsecond",
			loc:      newYork,
			dateFlag: "20261230",
			wantDate: "2026-12-30",
			included: []string{
				"2026-12-30T20:00:00-05:00",
				"2026-12-31T01:00:00Z", // same instant as 20:00-05:00
				"2026-12-30T23:59:59.999999999-05:00",
			},
			excluded: []string{
				"2026-12-29T23:59:59.999999999-05:00",
				"2026-12-31T00:00:00-05:00",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldLocal := time.Local
			time.Local = tt.loc
			defer func() { time.Local = oldLocal }()

			since, err := ParseDateYYYYMMDD(tt.dateFlag)
			must.NoErr(t, err)
			until := EndOfDay(since)

			var all []UsageEntry
			for _, raw := range append(append([]string{}, tt.included...), tt.excluded...) {
				ts, err := time.Parse(time.RFC3339Nano, raw)
				must.NoErr(t, err)
				all = append(all, UsageEntry{Timestamp: ts, InputTokens: 10})
			}

			filtered := (LoadResult{Entries: all}).Filter(FilterOptions{Since: since, Until: until})
			if len(filtered) != len(tt.included) {
				t.Fatalf("filtered count = %d, want %d", len(filtered), len(tt.included))
			}
			daily := AggregateDaily(filtered)
			if len(daily) != 1 || daily[0].Date != tt.wantDate || daily[0].InputTokens != len(tt.included)*10 {
				t.Fatalf("daily = %+v, want one %s row with %d input tokens", daily, tt.wantDate, len(tt.included)*10)
			}
		})
	}
}

func TestLocalDateRangeAcrossDST(t *testing.T) {
	for _, tc := range []struct {
		name     string
		tz       string
		date     string
		wantDate string
		wantDur  time.Duration
		sample   string
	}{
		{"New York spring forward", "America/New_York", "20260308", "2026-03-08", 23 * time.Hour, "2026-03-08T23:59:59.500-04:00"},
		{"New York fall back", "America/New_York", "20261101", "2026-11-01", 25 * time.Hour, "2026-11-01T23:59:59.500-05:00"},
		{"Havana day before midnight spring forward", "America/Havana", "20260307", "2026-03-07", 24 * time.Hour, "2026-03-07T23:30:00-05:00"},
		{"Havana midnight spring forward", "America/Havana", "20260308", "2026-03-08", 23 * time.Hour, "2026-03-08T01:00:00-04:00"},
		{"Santiago day before midnight spring forward", "America/Santiago", "20260905", "2026-09-05", 24 * time.Hour, "2026-09-05T23:30:00-04:00"},
		{"Santiago midnight spring forward", "America/Santiago", "20260906", "2026-09-06", 23 * time.Hour, "2026-09-06T01:00:00-03:00"},
		{"Santiago midnight fall back", "America/Santiago", "20260404", "2026-04-04", 25 * time.Hour, "2026-04-04T23:30:00-04:00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loc, err := time.LoadLocation(tc.tz)
			if err != nil {
				t.Skipf("tzdata unavailable for %s: %v", tc.tz, err)
			}
			oldLocal := time.Local
			time.Local = loc
			defer func() { time.Local = oldLocal }()

			since, err := ParseDateYYYYMMDD(tc.date)
			must.NoErr(t, err)
			until := EndOfDay(since)
			if since.Format("2006-01-02") != tc.wantDate || until.Format("2006-01-02") != tc.wantDate {
				t.Fatalf("bounds = [%s, %s], want date %s", since, until, tc.wantDate)
			}
			if got := until.Add(time.Nanosecond).Sub(since); got != tc.wantDur {
				t.Fatalf("day duration = %v, want %v", got, tc.wantDur)
			}
			if since.Add(-time.Nanosecond).In(loc).Format("2006-01-02") == tc.wantDate ||
				until.Add(time.Nanosecond).In(loc).Format("2006-01-02") == tc.wantDate {
				t.Fatalf("bounds [%s, %s] do not span full local day %s", since, until, tc.wantDate)
			}
			ts, err := time.Parse(time.RFC3339Nano, tc.sample)
			must.NoErr(t, err)
			filtered := (LoadResult{Entries: []UsageEntry{{Timestamp: ts, InputTokens: 1}}}).Filter(FilterOptions{Since: since, Until: until})
			if daily := AggregateDaily(filtered); len(daily) != 1 || daily[0].Date != tc.wantDate {
				t.Fatalf("sample %s produced daily %+v, want one %s row", tc.sample, daily, tc.wantDate)
			}
		})
	}
}
