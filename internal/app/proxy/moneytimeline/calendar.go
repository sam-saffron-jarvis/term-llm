package moneytimeline

import (
	"fmt"
	"sort"
	"time"
)

const dateLayout = "2006-01-02"

// Selection describes the requested local dates and optional daily grain.
type Selection struct {
	Range, From, To, Grain string
}

// New builds a preset's local calendar and empty response.
func New(now time.Time, loc *time.Location, period string) (Response, error) {
	return (Selection{Range: period}).Calendar(now, loc)
}

// Calendar validates and expands a selection into chart buckets.
func (s Selection) Calendar(now time.Time, loc *time.Location) (Response, error) {
	today := now.In(loc).Format(dateLayout)
	startDate, endDate, days, err := s.dates(today)
	if err != nil {
		return Response{}, err
	}
	startCivil, _ := time.Parse(dateLayout, startDate)
	start := localBoundary(startCivil, loc)
	end := now
	exclusive := endDate != today
	if exclusive {
		last, _ := time.Parse(dateLayout, endDate)
		end = localBoundary(last.AddDate(0, 0, 1), loc)
	}
	grain := "day"
	if s.Grain != "day" {
		if days == 1 {
			grain = "hour"
		} else if days > 62 {
			grain = "week"
		}
	}
	result := Response{Timezone: loc.String(), Range: s.Range, Start: start, End: end, Currencies: []string{}, Grain: grain, From: s.From, To: s.To, exclusiveEnd: exclusive, days: days}
	for civil, from := startCivil, start; ; {
		var to time.Time
		var label string
		if grain == "hour" {
			to, label = from.Add(time.Hour), from.Format("2006-01-02 15:04 -0700")
		} else {
			label = civil.Format(dateLayout)
			days := 1
			if grain == "week" {
				days = 7 - (int(civil.Weekday())+6)%7
			}
			civil = civil.AddDate(0, 0, days)
			to = localBoundary(civil, loc)
		}
		last := !to.Before(end)
		if last {
			to = end
		}
		if to.After(from) || len(result.Buckets) == 0 && last && to.Equal(from) {
			result.Buckets = append(result.Buckets, Bucket{Start: from, End: to, Label: label, Series: []Series{}})
		}
		if last {
			return result, nil
		}
		from = to
	}
}

// BillingPeriod returns the half-open calendar day or month containing local.
// Advance civil dates, not elapsed hours, including when midnight is skipped.
func BillingPeriod(local time.Time, period string) (start, end time.Time) {
	y, m, d := local.Date()
	months, days := 0, 1
	if period == "month" {
		d, months, days = 1, 1, 0
	}
	civil := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	return localBoundary(civil, local.Location()), localBoundary(civil.AddDate(0, months, days), local.Location())
}

// time.Date may move midnight backward on a DST gap. Use the first instant
// of that date (or the next available date when a civil day was skipped).
func localBoundary(civil time.Time, loc *time.Location) time.Time {
	y, m, d := civil.Date()
	guess := time.Date(y, m, d, 0, 0, 0, 0, loc)
	h, min, sec := guess.Clock()
	label := civil.Format(dateLayout)
	if h == 0 && min == 0 && sec == 0 && guess.Format(dateLayout) == label && guess.Add(-time.Second).Format(dateLayout) != label {
		return guess
	}
	base := civil.Unix() - 2*86400
	n := sort.Search(4*86400, func(n int) bool { return time.Unix(base+int64(n), 0).In(loc).Format(dateLayout) >= label })
	return time.Unix(base+int64(n), 0).In(loc)
}

func (s Selection) dates(today string) (string, string, int, error) {
	if s.Grain != "" && s.Grain != "day" {
		return "", "", 0, fmt.Errorf("grain must be day when specified")
	}
	if s.Range == "custom" {
		from, ferr := time.Parse(dateLayout, s.From)
		to, terr := time.Parse(dateLayout, s.To)
		if ferr != nil || terr != nil || from.Format(dateLayout) != s.From || to.Format(dateLayout) != s.To || from.Year() < 1 || to.Year() < 1 {
			return "", "", 0, fmt.Errorf("from and to must be YYYY-MM-DD dates")
		}
		if s.From > s.To || s.To > today {
			return "", "", 0, fmt.Errorf("range must end on or before today and start on or before its end")
		}
		if to.After(from.AddDate(0, 0, 399)) {
			return "", "", 0, fmt.Errorf("range cannot exceed 400 days")
		}
		days := int(to.Sub(from)/(24*time.Hour)) + 1
		return s.From, s.To, days, nil
	}
	days := rangeDays(s.Range)
	if days == 0 || s.From != "" || s.To != "" {
		return "", "", 0, fmt.Errorf("invalid timeline range")
	}
	date, _ := time.Parse(dateLayout, today)
	return date.AddDate(0, 0, 1-days).Format(dateLayout), today, days, nil
}

// BucketIndex assigns a timestamp to a half-open bucket, including the chart's
// end in its final bucket only for a chart ending at now.
func (r Response) BucketIndex(t time.Time) int {
	if t.After(r.End) || r.exclusiveEnd && t.Equal(r.End) {
		return -1
	}
	return sort.Search(len(r.Buckets), func(i int) bool { return r.Buckets[i].Start.After(t) }) - 1
}

// PreviousWindow returns the preceding calendar span for custom ranges. The
// presets keep their existing elapsed comparison, capped at the current start.
func (r Response) PreviousWindow() (start, end time.Time) {
	loc := r.Start.Location()
	date := r.Start.Format(dateLayout)
	if r.Range == "custom" {
		date = r.From
	}
	civil, _ := time.Parse(dateLayout, date)
	start = localBoundary(civil.AddDate(0, 0, -r.days), loc)
	if r.Range == "custom" {
		return start, r.Start
	}
	end = start.Add(r.End.Sub(r.Start))
	if end.After(r.Start) {
		end = r.Start
	}
	return start, end
}

func ValidRange(period string) bool { return period == "custom" || rangeDays(period) != 0 }

func rangeDays(period string) int {
	switch period {
	case "today":
		return 1
	case "7d":
		return 7
	case "30d":
		return 30
	default:
		return 0
	}
}
