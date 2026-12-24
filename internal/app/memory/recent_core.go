package memory

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// This file is the pure recent.md model: it parses, dates, expires, fits and
// renders items. The caller supplies the time and does all I/O.

type recentRoom struct {
	Name  string
	Days  int // UTC dates an item stays visible, counting its own; 0 never expires
	Share int // percent of the byte budget
}

const recentRulesRoom = 0

var recentRooms = [...]recentRoom{
	{"Rules and preferences", 0, 20},
	{"Active work", 7, 35},
	{"Waiting on others", 21, 15},
	{"Infrastructure and quirks", 30, 30},
}

func recentRoomIndex(name string) int {
	return slices.IndexFunc(recentRooms[:], func(room recentRoom) bool {
		return strings.EqualFold(room.Name, strings.TrimSpace(name))
	})
}

const (
	recentHeading      = "## Current state"
	recentHeadingStamp = "2006-01-02 15:04Z"
	recentDay          = time.DateOnly
)

var recentDateSuffix = regexp.MustCompile(`\s+\[(\d{4}-\d{2}-\d{2})\]$`)

type recentItem struct {
	ID   int // position when loaded; zero for an item added by this run
	Room int
	Text string
	Day  string // date written on disk; empty when a person left it off
	At   time.Time
}

// recentKey identifies text exactly apart from whitespace. It cannot recognise
// a paraphrase.
func recentKey(text string) string {
	sum := sha256.Sum256([]byte(strings.Join(strings.Fields(text), " ")))
	return fmt.Sprintf("%x", sum[:12])
}

// parseRecent reads the managed format, accepting hand-written bullets, dates
// and wrapped lines. ok is false when any line would otherwise be lost.
func parseRecent(content string) (items []recentItem, ok bool) {
	room := -1
	var bullets []recentItem
	open := false // the previous line belongs to a bullet
	for i, line := range strings.Split(strings.TrimSpace(strings.TrimPrefix(content, "\ufeff")), "\n") {
		line = strings.TrimRight(line, " \t\r")
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			open = false
		case i == 0 && isRecentHeading(line):
		case strings.HasPrefix(line, "### "):
			if room = recentRoomIndex(line[4:]); room < 0 {
				return nil, false
			}
			open = false
		case room >= 0 && (strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ")):
			text := strings.TrimSpace(line[2:])
			if text == "" {
				return nil, false
			}
			bullets = append(bullets, recentItem{Room: room, Text: text})
			open = true
		case open && line != strings.TrimLeft(line, " \t"):
			bullets[len(bullets)-1].Text += " " + trimmed
		default:
			return nil, false
		}
	}
	for i := range bullets {
		bullets[i].Text, bullets[i].Day = splitRecentDate(bullets[i].Text)
	}
	return bullets, true
}

// isRecentHeading accepts the bare or stamped heading only: rendering replaces
// the line, so anything else written on it would be lost.
func isRecentHeading(line string) bool {
	stamp, ok := strings.CutPrefix(line, recentHeading)
	if !ok || stamp == "" {
		return ok
	}
	_, err := time.Parse(" ("+recentHeadingStamp+")", stamp)
	return err == nil
}

func splitRecentDate(text string) (string, string) {
	match := recentDateSuffix.FindStringSubmatchIndex(text)
	if match == nil {
		return text, ""
	}
	day := text[match[2]:match[3]]
	if _, err := time.Parse(recentDay, day); err != nil {
		return text, ""
	}
	return text[:match[0]], day
}

func renderRecentBody(items []recentItem) string {
	var b strings.Builder
	for room := range recentRooms {
		first := true
		for _, item := range items {
			if item.Room != room {
				continue
			}
			if first {
				fmt.Fprintf(&b, "\n### %s\n\n", recentRooms[room].Name)
				first = false
			}
			b.WriteString("- " + item.Text)
			if item.Day != "" {
				b.WriteString(" [" + item.Day + "]")
			}
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func renderRecent(items []recentItem, now time.Time) string {
	return recentHeading + " (" + now.UTC().Format(recentHeadingStamp) + ")\n" + renderRecentBody(items)
}

// minRecentBytes is the smallest budget that can hold any one-character item.
var minRecentBytes = func() int {
	least := 0
	for room := range recentRooms {
		least = max(least, len(renderRecent([]recentItem{{Room: room, Text: "x", Day: recentDay}}, time.Time{})))
	}
	return least
}()

func recentStartOfDay(t time.Time) time.Time { return t.UTC().Truncate(24 * time.Hour) }

// recentExpired reports whether an item dated at has left its room. A seven-day
// room shows an item on its own UTC date and the six after it.
func recentExpired(room int, at, now time.Time) bool {
	days := recentRooms[room].Days
	return days > 0 && !recentStartOfDay(now).Before(recentStartOfDay(at).AddDate(0, 0, days))
}

// recentLedger is the working set for one run plus the fences that stop older
// evidence from restoring retired text.
type recentLedger struct {
	Items  []recentItem
	Fences []recentFence
	Lost   []recentLoss
}

// recentLoss reports an item that left the file, identified by hash only.
type recentLoss struct {
	Reason string
	Item   recentItem
}

func (l recentLoss) String() string {
	return fmt.Sprintf("%s %s (%s, %s)", l.Reason, recentKey(l.Item.Text)[:8], recentRooms[l.Item.Room].Name, l.Item.Day)
}

// recentFence blocks evidence up to At from adding a retired text again. By
// names the item that replaced it, whose later clock also applies.
type recentFence struct {
	Key  string    `json:"k"`
	Room int       `json:"r"`
	At   time.Time `json:"t"`
	By   string    `json:"by,omitempty"`
}

type recentClock struct {
	Room int       `json:"r"`
	At   time.Time `json:"t"`
}

const maxRecentFences = 256

// openRecentLedger dates the parsed items. Stored clocks only add precision to
// an unchanged line: hand edits win, and a line removed by hand is fenced.
func openRecentLedger(items []recentItem, clocks map[string]recentClock, fences []recentFence, fileTime, now time.Time) *recentLedger {
	ledger := &recentLedger{Fences: slices.Clone(fences)}
	today := now.UTC().Format(recentDay)
	for _, item := range items {
		if item.Day == "" || item.Day > today {
			item.Day = today
		}
		clock, known := clocks[recentKey(item.Text)]
		if known && clock.At.UTC().Format(recentDay) == item.Day {
			item.At = clock.At
		} else {
			// Only the day is known. Use the file time within it, so evidence
			// from before the edit cannot override the edit.
			start, _ := time.Parse(recentDay, item.Day)
			item.At = fileTime.UTC()
			if item.At.Before(start) {
				item.At = start
			} else if end := start.AddDate(0, 0, 1).Add(-time.Nanosecond); item.At.After(end) {
				item.At = end
			}
		}
		if i := ledger.find(recentKey(item.Text)); i >= 0 {
			ledger.absorb(i, item)
			continue
		}
		ledger.Items = append(ledger.Items, item)
	}
	for key, clock := range clocks {
		if ledger.find(key) < 0 {
			// A coarse or restored file time must not predate the evidence that
			// the deleted line already had.
			at := fileTime
			if clock.At.After(at) {
				at = clock.At
			}
			ledger.retire(key, "", clock.Room, at)
		}
	}
	for i := range ledger.Items {
		ledger.Items[i].ID = i + 1
		ledger.unfence(recentKey(ledger.Items[i].Text))
	}
	return ledger
}

func (l *recentLedger) find(key string) int {
	return slices.IndexFunc(l.Items, func(item recentItem) bool { return recentKey(item.Text) == key })
}

// absorb folds a second copy of item i into it; the newest one's date and room win.
func (l *recentLedger) absorb(i int, item recentItem) {
	if item.At.After(l.Items[i].At) {
		l.Items[i].Room, l.Items[i].At, l.Items[i].Day = item.Room, item.At, item.Day
	}
}

func (l *recentLedger) stamp(i int, at time.Time) {
	l.Items[i].At, l.Items[i].Day = at, at.UTC().Format(recentDay)
}

// retire fences key and carries every text it had replaced forward with it.
func (l *recentLedger) retire(key, by string, room int, at time.Time) {
	l.release(key, by, at)
	l.unfence(key)
	l.Fences = append(l.Fences, recentFence{Key: key, Room: room, At: at, By: by})
}

// release repoints lineage at a successor, or freezes it when there is none.
func (l *recentLedger) release(key, by string, at time.Time) {
	for i := range l.Fences {
		if l.Fences[i].By == key {
			l.Fences[i].By = by
			if at.After(l.Fences[i].At) {
				l.Fences[i].At = at
			}
		}
	}
}

func (l *recentLedger) unfence(key string) {
	l.Fences = slices.DeleteFunc(l.Fences, func(f recentFence) bool { return f.Key == key })
}

// fenced reports whether evidence is too old to restore key. Evidence with no
// reliable time never passes a fence.
func (l *recentLedger) fenced(key string, source recentSource) bool {
	for _, fence := range l.Fences {
		if fence.Key != key {
			continue
		}
		if source.Unresolved || !source.At.After(fence.At) {
			return true
		}
		if i := l.find(fence.By); i >= 0 && !source.At.After(l.Items[i].At) {
			return true
		}
	}
	return false
}

func (l *recentLedger) pruneFences(now time.Time) {
	l.Fences = slices.DeleteFunc(l.Fences, func(f recentFence) bool {
		return l.find(f.By) < 0 && recentExpired(f.Room, f.At, now)
	})
	slices.SortFunc(l.Fences, func(a, b recentFence) int {
		return cmp.Or(a.At.Compare(b.At), strings.Compare(a.Key, b.Key))
	})
	if extra := len(l.Fences) - maxRecentFences; extra > 0 {
		l.Fences = l.Fences[extra:]
	}
}

// lose removes item i and records why.
func (l *recentLedger) lose(i int, reason string) {
	l.Lost = append(l.Lost, recentLoss{reason, l.Items[i]})
	l.Items = slices.Delete(l.Items, i, i+1)
}

// drop loses item i without fencing it: nothing contradicted the fact.
func (l *recentLedger) drop(i int, reason string) {
	l.release(recentKey(l.Items[i].Text), "", l.Items[i].At)
	l.lose(i, reason)
}

func (l *recentLedger) expire(now time.Time) {
	for i := len(l.Items) - 1; i >= 0; i-- {
		if recentExpired(l.Items[i].Room, l.Items[i].At, now) {
			l.drop(i, "expired")
		}
	}
}

// fit evicts whole items until the rendered file is within maxBytes.
func (l *recentLedger) fit(maxBytes int, now time.Time) {
	for len(l.Items) > 0 && len(renderRecent(l.Items, now)) > maxBytes {
		l.drop(l.victim(maxBytes), "evicted")
	}
}

// victim is the oldest item in the room furthest over its share, then the oldest
// item outside the rules room, then the oldest rule.
func (l *recentLedger) victim(maxBytes int) int {
	heaviest, most := -1, int64(0)
	for room := range recentRooms {
		used := len(renderRecentBody(slices.DeleteFunc(slices.Clone(l.Items), func(item recentItem) bool { return item.Room != room })))
		if over := int64(used)*100 - int64(maxBytes)*int64(recentRooms[room].Share); room != recentRulesRoom && over > most {
			heaviest, most = room, over
		}
	}
	oldest := func(eligible func(room int) bool) int {
		found := -1
		for i, item := range l.Items {
			if eligible(item.Room) && (found < 0 || item.At.Before(l.Items[found].At)) {
				found = i
			}
		}
		return found
	}
	if heaviest >= 0 {
		return oldest(func(room int) bool { return room == heaviest })
	}
	if i := oldest(func(room int) bool { return room != recentRulesRoom }); i >= 0 {
		return i
	}
	return oldest(func(int) bool { return true })
}

func (l *recentLedger) clocks() map[string]recentClock {
	clocks := make(map[string]recentClock, len(l.Items))
	for _, item := range l.Items {
		clocks[recentKey(item.Text)] = recentClock{item.Room, item.At.UTC()}
	}
	return clocks
}
