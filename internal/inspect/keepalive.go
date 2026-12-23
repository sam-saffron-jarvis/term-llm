package inspect

import (
	"cmp"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/llm/cachewarm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
)

// StatRow is one line of a statistics section. Viewers format Time themselves,
// after Value, because only they know the clock and the time zone.
type StatRow struct {
	Label string     `json:"label"`
	Value string     `json:"value,omitempty"`
	Time  *time.Time `json:"time,omitempty"`
}

// CacheKeepalive describes how a session's prompt cache is kept alive while
// tools run: now, if eng has the session loaded, and from its saved records.
// It changes nothing and is safe during a run.
func CacheKeepalive(store session.Store, eng *engine.Engine, sessionID string) []StatRow {
	records := core.SessionRecords{Store: session.EngineRecords(store)}
	stats, err := cachewarm.LoadStats(records, sessionID)
	if eng != nil {
		stats.Current = eng.CurrentKeepalive(sessionID)
	}
	return keepaliveRows(stats, err == nil && records.Store != nil)
}

// keepaliveRows takes whether the saved part of stats is known.
func keepaliveRows(stats cachewarm.Stats, saved bool) []StatRow {
	var rows []StatRow
	now, last := stats.Current, stats.Last
	switch {
	case now != nil:
		rows = append(rows, StatRow{Label: "Now", Value: keepaliveState(*now)})
		if !now.Due.IsZero() {
			rows = append(rows, StatRow{Label: "Next request", Time: &now.Due})
		}
		rows = append(rows,
			StatRow{Label: "Interval", Value: shortDuration(now.Interval) + " after the last request"},
			StatRow{Label: "Model", Value: now.Model},
			StatRow{Label: "Requests", Value: requestsOf(*now)},
			StatRow{Label: "Spent", Value: spent(now.SpentUSD, now.Requests, now.Unpriced)},
			StatRow{Label: "Extra cost of a miss", Value: missCost(*now)})
	case saved && last == nil:
		return []StatRow{
			{Label: "Now", Value: "No active timer here"},
			{Label: "Earlier", Value: "No keepalives recorded. They need prompt_cache_keepalive and tools that outlast the interval"},
		}
	default:
		rows = append(rows, StatRow{Label: "Now", Value: "No active timer here"})
	}
	if !saved {
		rows = append(rows, StatRow{Label: "Earlier", Value: "Saved keepalives are unavailable"})
	}
	// The running batch is saved after each request, so it can be the last one.
	if last != nil && (now == nil || !last.Started.Equal(now.Started)) {
		at := cmp.Or(last.Ended, last.Started)
		rows = append(rows,
			StatRow{Label: "Last wait", Value: fmt.Sprintf("%s requests with %s, every %s. %s.", requestsOf(*last), last.Model, shortDuration(last.Interval), sentence(stopReason(last.Stopped))), Time: &at},
			StatRow{Label: "Last wait spent", Value: spent(last.SpentUSD, last.Requests, last.Unpriced)},
			StatRow{Label: "Extra cost of a miss then", Value: missCost(*last)})
	}
	if stats.Requests > 0 {
		rows = append(rows, StatRow{Label: "This conversation", Value: plural(stats.Requests, "request") + ", " + spent(stats.SpentUSD, stats.Requests, stats.Unpriced)})
	}
	if now == nil && last == nil {
		return rows
	}
	return append(rows, StatRow{Label: "Costs", Value: "Estimates from standard API list prices, not your bill or plan usage"})
}

func keepaliveState(b cachewarm.Batch) string {
	switch {
	case b.Stopped != "":
		return "No more requests for these tools: " + stopReason(b.Stopped)
	case b.Asking:
		return "Paused while you are asked something"
	case b.Due.IsZero():
		return "Sending a request"
	default:
		return "Waiting for tools"
	}
}

func stopReason(stop cachewarm.Stop) string {
	switch stop {
	case cachewarm.StopTools:
		return "the tools finished"
	case cachewarm.StopLimit:
		return "the request limit was reached"
	case cachewarm.StopBudget:
		return "another would reach or exceed the estimated extra cost of a miss"
	case cachewarm.StopMiss:
		return "less than half the prompt was still cached"
	case cachewarm.StopFailed:
		return "a request failed"
	case cachewarm.StopQuestion:
		return "you were asked something"
	case cachewarm.StopLate:
		return "a request came due too late"
	default:
		return "still running elsewhere, or interrupted"
	}
}

func sentence(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

func requestsOf(b cachewarm.Batch) string {
	return fmt.Sprintf("%d of at most %d", b.Requests, b.MaxRequests)
}

func spent(usd float64, requests, unpriced int) string {
	switch {
	case unpriced == 0:
		return "about " + dollars(usd)
	case unpriced >= requests:
		return "unknown cost"
	default:
		return fmt.Sprintf("about %s, plus %s of unknown cost", dollars(usd), plural(unpriced, "request"))
	}
}

func missCost(b cachewarm.Batch) string {
	if b.MissUSD <= 0 {
		return "Unknown, no local price for this model. Only the request limit applies"
	}
	return "about " + dollars(b.MissUSD) + ". Requests stop before their estimated total reaches it"
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// dollars keeps two significant digits, however small the amount.
func dollars(usd float64) string {
	if usd <= 0 {
		return "$0"
	}
	decimals := 2
	if usd < 1 {
		decimals = max(3, 1-int(math.Floor(math.Log10(usd))))
	}
	return fmt.Sprintf("$%.*f", decimals, usd)
}

// shortDuration turns 27m0s into 27m.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	return s
}
