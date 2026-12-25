package memory

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

var recentNow = time.Date(2026, 12, 24, 1, 45, 0, 0, time.UTC)

const (
	rulesRoom = iota
	activeRoom
	waitingRoom
	infraRoom
)

func recentTestItem(room int, text string, at time.Time) recentItem {
	return recentItem{Room: room, Text: text, At: at, Day: at.UTC().Format(recentDay)}
}

func newTestLedger(items ...recentItem) *recentLedger {
	for i := range items {
		items[i].ID = i + 1
	}
	return &recentLedger{Items: items}
}

func (l *recentLedger) texts() []string {
	out := []string{}
	for _, item := range l.Items {
		out = append(out, item.Text)
	}
	return out
}

func rawEdits(t *testing.T, edits ...any) []json.RawMessage {
	t.Helper()
	out := make([]json.RawMessage, len(edits))
	for i, edit := range edits {
		data, err := json.Marshal(edit)
		must.NoErr(t, err)
		out[i] = data
	}
	return out
}

func addRecent(section, text string, source int) map[string]any {
	return map[string]any{"op": "add", "section": section, "text": text, "source": source}
}
func replaceRecent(id int, text string, source int) map[string]any {
	return map[string]any{"op": "replace", "id": id, "text": text, "source": source}
}
func confirmRecent(id, source int) map[string]any {
	return map[string]any{"op": "confirm", "id": id, "source": source}
}
func removeRecent(id, source int) map[string]any {
	return map[string]any{"op": "remove", "id": id, "source": source, "reason": "resolved"}
}

func TestParseRecentRoundTripsAndToleratesHandEdits(t *testing.T) {
	canonical := `## Current state (2026-12-24 01:45Z)

### Rules and preferences

- Use make test, never go test [2026-10-01]

### Active work

- Ship 界 [draft] [2026-12-20]
- See [2026-12-01] notes [2026-12-24]
`
	items, ok := parseRecent(canonical)
	if !ok || len(items) != 3 || items[2].Text != "See [2026-12-01] notes" || items[2].Day != "2026-12-24" {
		t.Fatalf("parse = %+v, %v", items, ok)
	}
	if got := renderRecent(items, recentNow); got != canonical {
		t.Fatalf("round trip changed the file:\n%s", got)
	}

	hand := "\ufeff## Current state\r\n### active work\r\n* No date\r\n- Bad date [2026-13-40]\r\n- Wrapped\r\n  onto two lines [2026-12-20]\r\n"
	items, ok = parseRecent(hand)
	want := []recentItem{{Room: activeRoom, Text: "No date"}, {Room: activeRoom, Text: "Bad date [2026-13-40]"}, {Room: activeRoom, Text: "Wrapped onto two lines", Day: "2026-12-20"}}
	if !ok || !slices.Equal(items, want) {
		t.Fatalf("hand edit = %+v, %v", items, ok)
	}

	for _, empty := range []string{"", " \n\t\n", "## Current state\n", renderRecent(nil, recentNow)} {
		if items, ok := parseRecent(empty); !ok || len(items) != 0 {
			t.Errorf("%q is not a managed empty file", empty)
		}
	}
	for _, foreign := range []string{"notes", "## Other\n", "## Current state\n\nprose", "## Current state (2026-12-24 00:00Z) note", "## Current state (note)", "## Current states", "### Active work\n- \u00a0\n- x", "### Projects\n- x", "- orphan", canonical + "\nstray line\n", canonical + "\n```\n"} {
		if _, ok := parseRecent(foreign); ok {
			t.Errorf("%q would lose content", foreign)
		}
	}
}

func TestOpenRecentLedgerDatesItems(t *testing.T) {
	edited := recentNow.Add(-time.Hour)
	precise := time.Date(2026, 12, 20, 9, 0, 0, 5, time.UTC)
	clocks := map[string]recentClock{
		recentKey("kept"):    {activeRoom, precise},
		recentKey("redated"): {activeRoom, precise},
		recentKey("deleted"): {activeRoom, precise},
	}
	ledger := openRecentLedger([]recentItem{
		{Room: activeRoom, Text: "kept", Day: "2026-12-20"},
		{Room: activeRoom, Text: "redated", Day: "2026-12-22"},
		{Room: activeRoom, Text: "undated"},
		{Room: activeRoom, Text: "future", Day: "2027-01-01"},
		{Room: activeRoom, Text: "repeat", Day: "2026-12-19"},
		{Room: infraRoom, Text: "repeat", Day: "2026-12-21"},
	}, clocks, []recentFence{{Key: recentKey("undated"), Room: activeRoom, At: recentNow}}, edited, recentNow)

	want := []time.Time{precise, time.Date(2026, 12, 22, 23, 59, 59, 999999999, time.UTC), edited, edited, time.Date(2026, 12, 21, 23, 59, 59, 999999999, time.UTC)}
	if len(ledger.Items) != len(want) {
		t.Fatalf("items = %+v", ledger.Items)
	}
	for i, item := range ledger.Items {
		if !item.At.Equal(want[i]) || item.Day != want[i].Format(recentDay) {
			t.Errorf("%s dated %v (%s), want %v", item.Text, item.At, item.Day, want[i])
		}
	}
	if ledger.Items[4].Room != infraRoom {
		t.Error("the newest duplicate did not win")
	}
	// Deleting a line by hand holds against older evidence; writing one by hand
	// overrides an earlier removal.
	if !ledger.fenced(recentKey("deleted"), recentSource{At: edited}) || ledger.fenced(recentKey("deleted"), recentSource{At: recentNow}) {
		t.Error("hand deletion is not fenced at the file time")
	}
	if len(ledger.Fences) != 1 {
		t.Errorf("fences = %+v", ledger.Fences)
	}
}

func TestHandDeletionIsFencedAtTheLaterClock(t *testing.T) {
	said := recentNow.Add(-time.Hour)
	key := recentKey("deleted")
	ledger := openRecentLedger(nil, map[string]recentClock{key: {activeRoom, said}}, nil, said.Add(-48*time.Hour), recentNow)
	if !ledger.fenced(key, recentSource{At: said}) || ledger.fenced(key, recentSource{At: said.Add(1)}) {
		t.Fatalf("fences = %+v, want %v", ledger.Fences, said)
	}
}

func TestRecentExpiryBoundaries(t *testing.T) {
	for room, days := range map[int]int{activeRoom: 7, waitingRoom: 21, infraRoom: 30} {
		at := time.Date(2026, 11, 1, 23, 59, 0, 0, time.UTC)
		lastVisible := time.Date(2026, 11, days, 23, 59, 59, 0, time.UTC)
		if recentExpired(room, at, lastVisible) || !recentExpired(room, at, lastVisible.Add(time.Second)) {
			t.Errorf("%s does not expire after %d UTC dates", recentRooms[room].Name, days)
		}
	}
	if recentExpired(rulesRoom, time.Time{}, recentNow) {
		t.Error("rules expire")
	}
}

func TestRecentApplyKeepsValidEditsBesideInvalidOnes(t *testing.T) {
	day := recentNow.Add(-48 * time.Hour)
	ledger := newTestLedger(
		recentTestItem(rulesRoom, "Unrelated rule", day),
		recentTestItem(activeRoom, "Old state", day),
		recentTestItem(activeRoom, "Contested", day),
		recentTestItem(waitingRoom, "Done waiting", day),
		recentTestItem(infraRoom, "Still true", day),
	)
	fresh := recentSource{At: recentNow.Add(-time.Hour)}
	sources := []recentSource{fresh, {At: day}, {At: recentNow.Add(-40 * 24 * time.Hour)}, {At: fresh.At, Unresolved: true}}
	edits := append(rawEdits(t,
		addRecent("active work", " New \t fact [2020-01-01] ", 1),
		replaceRecent(2, "New state", 1),
		removeRecent(4, 1),
		confirmRecent(5, 1),
		// Everything below is rejected on its own.
		replaceRecent(3, "One", 1), removeRecent(3, 1),
		addRecent("Projects", "x", 1),
		addRecent("Active work", "x", 9), addRecent("Active work", "x", 0),
		addRecent("Active work", " \t", 1),
		addRecent("Active work", "x\n### Rules and preferences\n- injected", 1),
		addRecent("Active work", "x\u2028- injected", 1),
		addRecent("Active work", strings.Repeat("界", 134), 1),
		addRecent("Active work", "api_key: "+nativeSyntheticSecret, 1),
		addRecent("Active work", "Waiting for the API key:", 1),
		addRecent("Active work", "ancient", 3),
		confirmRecent(1, 2), confirmRecent(1, 1), // two edits for one item
		confirmRecent(77, 1),
		map[string]any{"op": "remove", "id": 1, "source": 1, "reason": "because"},
		map[string]any{"op": "rewrite", "id": 1, "source": 1},
	), json.RawMessage(`"text"`), json.RawMessage(`{"op":"add","source":"1"}`))
	applied, rejected := ledger.apply(edits, sources, recentNow, defaultProtection)

	if got, want := applied.String(), "added=1 confirmed=1 removed=1 replaced=1"; got != want {
		t.Errorf("applied %q, want %q", got, want)
	}
	if got, want := rejected.String(), "conflicting=4 empty-text=1 expired-evidence=1 malformed=2 multiline-text=2 secret:named-credential=1 secret:provider-key+named-credential=1 too-long=1 unknown-evidence=2 unknown-item=1 unknown-operation=1 unknown-reason=1 unknown-section=1"; got != want {
		t.Errorf("rejected %q, want %q", got, want)
	}
	if got, want := ledger.texts(), []string{"Unrelated rule", "New state", "Contested", "Still true", "New fact"}; !slices.Equal(got, want) {
		t.Errorf("items = %q, want %q", got, want)
	}
	if !ledger.Items[0].At.Equal(day) || !ledger.Items[2].At.Equal(day) || !ledger.Items[3].At.Equal(fresh.At) {
		t.Error("a rejected edit moved a clock, or a confirmation did not")
	}
}

func TestRecentInvalidEditStillConflicts(t *testing.T) {
	old := recentNow.Add(-48 * time.Hour)
	for name, invalid := range map[string]any{
		"too long":  replaceRecent(1, strings.Repeat("x", maxRecentItemBytes+1), 1),
		"secret":    replaceRecent(1, "api_key: "+nativeSyntheticSecret, 1),
		"malformed": map[string]any{"op": "replace", "id": 1, "source": 1, "text": 5},
		"evidence":  confirmRecent(1, 9),
	} {
		for _, edits := range [][]any{{invalid, removeRecent(1, 1)}, {removeRecent(1, 1), invalid}} {
			ledger := newTestLedger(recentTestItem(activeRoom, "Contested", old), recentTestItem(activeRoom, "Sibling", old))
			applied, rejected := ledger.apply(rawEdits(t, append(edits, replaceRecent(2, "Updated", 1))...), []recentSource{{At: recentNow}}, recentNow, defaultProtection)
			if got := ledger.texts(); !slices.Equal(got, []string{"Contested", "Updated"}) || applied.String() != "replaced=1" || rejected["conflicting"] != 1 {
				t.Errorf("%s: %q, applied %s, rejected %s", name, got, applied, rejected)
			}
		}
	}
}

func TestRecentClocksNeverRegress(t *testing.T) {
	at := func(minutes int) time.Time { return recentNow.Add(time.Duration(minutes) * time.Minute) }
	sources := []recentSource{{At: at(-30)}, {At: at(-20)}, {At: at(-10)}, {At: at(-5), Unresolved: true}}
	apply := func(ledger *recentLedger, edits ...any) string {
		applied, rejected := ledger.apply(rawEdits(t, edits...), sources, recentNow, defaultProtection)
		for i := range ledger.Items {
			ledger.Items[i].ID = i + 1
		}
		return strings.TrimSpace(applied.String() + " " + rejected.String())
	}

	// Same day, one minute apart: older, equal and undated evidence all lose.
	ledger := newTestLedger(recentTestItem(activeRoom, "A", at(-20)))
	for source, want := range map[int]string{1: "stale-evidence=1", 2: "stale-evidence=1", 4: "undated-evidence=1"} {
		for _, edit := range []any{replaceRecent(1, "B", source), confirmRecent(1, source), removeRecent(1, source), addRecent("Active work", "A", source)} {
			if got := apply(ledger, edit); got != want || !ledger.Items[0].At.Equal(at(-20)) || ledger.Items[0].Text != "A" {
				t.Fatalf("%v: %s, items %+v", edit, got, ledger.Items)
			}
		}
	}

	// A -> B -> C. No evidence as old as C's may bring A or B back.
	ledger = newTestLedger(recentTestItem(activeRoom, "A", at(-40)))
	apply(ledger, replaceRecent(1, "B", 1))
	apply(ledger, replaceRecent(1, "C", 2))
	apply(ledger, confirmRecent(1, 3))
	for _, text := range []string{"A", "B", "  A  "} {
		for source := 1; source <= 4; source++ {
			if got := apply(ledger, addRecent("Rules and preferences", text, source)); got != "retired-text=1" {
				t.Fatalf("%q returned from evidence %d: %s", text, source, got)
			}
		}
	}
	if got := apply(ledger, removeRecent(1, 3)); got != "stale-evidence=1" {
		t.Fatal(got)
	}
	sources[2].At = at(-1)
	if got := apply(ledger, removeRecent(1, 3)); got != "removed=1" {
		t.Fatal(got)
	}
	for _, text := range []string{"A", "B", "C"} {
		if got := apply(ledger, addRecent("Active work", text, 2)); got != "retired-text=1" {
			t.Fatalf("%q returned after removal: %s", text, got)
		}
	}
	sources[0].At = at(0)
	if got := apply(ledger, addRecent("Active work", "A", 1)); got != "added=1" {
		t.Fatalf("newer evidence could not restore a fact: %s", got)
	}
}

func TestRecentEditsApplyInEvidenceOrder(t *testing.T) {
	ledger := newTestLedger(recentTestItem(activeRoom, "A", recentNow.Add(-3*time.Hour)))
	sources := []recentSource{{At: recentNow.Add(-2 * time.Hour)}, {At: recentNow.Add(-time.Hour)}}
	ledger.apply(rawEdits(t, addRecent("Active work", "A", 2), removeRecent(1, 1)), sources, recentNow, defaultProtection)
	if len(ledger.Items) != 1 || !ledger.Items[0].At.Equal(sources[1].At) {
		t.Fatalf("a later restatement lost to an earlier removal: %+v", ledger.Items)
	}
	// Replacing one item with another's text merges them.
	ledger = newTestLedger(recentTestItem(activeRoom, "A", recentNow.Add(-3*time.Hour)), recentTestItem(infraRoom, "B", recentNow.Add(-3*time.Hour)))
	ledger.apply(rawEdits(t, replaceRecent(1, "B", 2)), sources, recentNow, defaultProtection)
	if !slices.Equal(ledger.texts(), []string{"B"}) || !ledger.Items[0].At.Equal(sources[1].At) || !ledger.fenced(recentKey("A"), sources[1]) {
		t.Fatalf("merge = %+v", ledger)
	}
}

func TestRecentFitEvictsWholeItemsInOrder(t *testing.T) {
	old := func(days int) time.Time { return recentNow.AddDate(0, 0, -days) }
	pad := strings.Repeat("p", 60)
	ledger := newTestLedger(
		recentTestItem(rulesRoom, "rule-old "+pad, old(300)),
		recentTestItem(infraRoom, "infra-oldest "+pad, old(20)),
		recentTestItem(activeRoom, "active-newer "+pad, old(1)),
		recentTestItem(activeRoom, "active-older "+pad, old(3)),
		recentTestItem(activeRoom, "active-middle "+pad, old(2)),
	)
	size := len(renderRecent(ledger.Items, recentNow))
	ledger.fit(size, recentNow)
	if len(ledger.Lost) != 0 {
		t.Fatal("evicted from a file that already fits")
	}
	// Active work is furthest over its share, so it gives up its oldest first.
	ledger.fit(size-1, recentNow)
	if len(ledger.Lost) != 1 || !strings.HasPrefix(ledger.Lost[0].Item.Text, "active-older") {
		t.Fatalf("lost %+v", ledger.Lost)
	}
	ledger.fit(len(renderRecent(ledger.Items[:1], recentNow)), recentNow)
	if len(ledger.Items) != 1 || ledger.Items[0].Room != rulesRoom {
		t.Fatalf("a rule was evicted before other rooms: %q", ledger.texts())
	}
	ledger.fit(minRecentBytes, recentNow)
	if len(ledger.Items) != 0 {
		t.Fatal("an oversized rule outlived the hard cap")
	}
	for _, loss := range ledger.Lost {
		if strings.Contains(loss.String(), pad) {
			t.Fatal("loss report quotes memory")
		}
	}
}

func TestRecentCoreInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	words := []string{"build", "界面", "deploy", "é", "password", "[2026-12-01]", "🙂", "- x", "### y", "API"}
	phrase := func() string {
		var out []string
		for range 1 + rng.Intn(12) {
			out = append(out, words[rng.Intn(len(words))])
		}
		return strings.Join(out, " ")
	}
	for round := range 300 {
		sources := make([]recentSource, 1+rng.Intn(5))
		for i := range sources {
			sources[i] = recentSource{At: recentNow.Add(-time.Duration(rng.Intn(60*24*60)) * time.Minute), Unresolved: rng.Intn(6) == 0}
		}
		ledger := newTestLedger()
		for range 4 {
			var edits []any
			for range rng.Intn(8) {
				switch rng.Intn(4) {
				case 0, 1:
					edits = append(edits, addRecent(recentRooms[rng.Intn(4)].Name, phrase(), 1+rng.Intn(len(sources))))
				case 2:
					edits = append(edits, replaceRecent(1+rng.Intn(4), phrase(), 1+rng.Intn(len(sources))))
				case 3:
					edits = append(edits, removeRecent(1+rng.Intn(4), 1+rng.Intn(len(sources))))
				}
			}
			before := map[string]time.Time{}
			for i := range ledger.Items {
				ledger.Items[i].ID = i + 1
				before[recentKey(ledger.Items[i].Text)] = ledger.Items[i].At
			}
			ledger.apply(rawEdits(t, edits...), sources, recentNow, defaultProtection)
			maxBytes := minRecentBytes + rng.Intn(600)
			ledger.fit(maxBytes, recentNow)
			ledger.pruneFences(recentNow)

			content := renderRecent(ledger.Items, recentNow)
			if len(content) > maxBytes || !utf8.ValidString(content) {
				t.Fatalf("round %d: %d bytes over cap %d", round, len(content), maxBytes)
			}
			items, ok := parseRecent(content)
			if !ok || renderRecent(items, recentNow) != content {
				t.Fatalf("round %d does not round trip:\n%s", round, content)
			}
			seen := map[string]bool{}
			for _, item := range ledger.Items {
				key := recentKey(item.Text)
				if seen[key] {
					t.Fatalf("round %d duplicated an item", round)
				}
				seen[key] = true
				if item.At.Before(before[key]) {
					t.Fatalf("round %d moved a clock back", round)
				}
			}
		}
	}
}

func TestUntouchedItemsSurviveFiftyRuns(t *testing.T) {
	ledger := newTestLedger(recentTestItem(rulesRoom, "Never rewrite this  rule", recentNow), recentTestItem(infraRoom, "Host is alpha", recentNow))
	want := renderRecentBody(ledger.Items)
	fences := []recentFence(nil)
	for run := range 50 {
		now := recentNow.Add(time.Duration(run) * 10 * time.Minute)
		items, ok := parseRecent(renderRecent(ledger.Items, now))
		if !ok {
			t.Fatal("unparseable")
		}
		ledger = openRecentLedger(items, ledger.clocks(), fences, now, now)
		ledger.apply(rawEdits(t, addRecent("Active work", fmt.Sprintf("step %d", run), 1)), []recentSource{{At: now}}, now, defaultProtection)
		ledger.Items = slices.DeleteFunc(ledger.Items, func(item recentItem) bool { return item.Room == activeRoom })
		ledger.fit(DefaultRecentMaxBytes, now)
		fences = ledger.Fences
	}
	if got := renderRecentBody(ledger.Items); got != want {
		t.Fatalf("untouched items changed:\n%s", got)
	}
}

func TestRecentFencesAreBounded(t *testing.T) {
	ledger := newTestLedger()
	for i := range maxRecentFences + 10 {
		ledger.retire(recentKey(fmt.Sprint(i)), "", rulesRoom, recentNow.Add(time.Duration(i)*time.Second))
	}
	ledger.retire(recentKey("expired"), "", activeRoom, recentNow.AddDate(0, 0, -7))
	ledger.pruneFences(recentNow)
	if len(ledger.Fences) != maxRecentFences || ledger.Fences[0].Key != recentKey("10") {
		t.Fatalf("kept %d fences starting %+v", len(ledger.Fences), ledger.Fences[0])
	}
}

func TestRecentRedactionCannotWedgeTheFile(t *testing.T) {
	ledger := newTestLedger(
		recentTestItem(infraRoom, "deploy password: hunter2hunter2", recentNow),
		recentTestItem(infraRoom, "Sam will send the API key:", recentNow),
		recentTestItem(infraRoom, "plain", recentNow),
	)
	ledger.redact(defaultProtection)
	if n := ledger.redact(defaultProtection); n != 0 {
		t.Errorf("redaction is not stable: %q", ledger.texts())
	}
	body := renderRecentBody(func() []recentItem {
		items := slices.Clone(ledger.Items)
		for i := range items {
			items[i].Day = ""
		}
		return items
	}())
	if len(ledger.Items) != 3 || strings.Contains(body, "hunter2") || defaultProtection.check(body) != nil {
		t.Errorf("redacted file is still unsafe or lost an item:\n%s", body)
	}
}

func TestRecentRedactionMergesAndKeepsLineage(t *testing.T) {
	newest := recentNow.Add(-time.Hour)
	for _, reverse := range []bool{false, true} {
		items := []recentItem{
			recentTestItem(infraRoom, "deploy password: hunter2hunter2", newest),
			recentTestItem(activeRoom, "deploy password: swordfish99", recentNow.Add(-72*time.Hour)),
		}
		if reverse {
			slices.Reverse(items)
		}
		ledger := newTestLedger(slices.Clone(items)...)
		for _, item := range items {
			ledger.Fences = append(ledger.Fences, recentFence{Key: recentKey("before " + item.Text), Room: item.Room, At: recentNow.AddDate(0, 0, -40), By: recentKey(item.Text)})
		}
		ledger.redact(defaultProtection)
		if len(ledger.Items) != 1 || !ledger.Items[0].At.Equal(newest) || ledger.Items[0].Room != infraRoom || ledger.Items[0].Day != newest.Format(recentDay) {
			t.Fatalf("items = %+v", ledger.Items)
		}
		ledger.pruneFences(recentNow) // drops these expired fences if orphaned
		for _, item := range items {
			if !ledger.fenced(recentKey("before "+item.Text), recentSource{At: newest}) {
				t.Error("redaction orphaned the fence of a replaced text")
			}
		}
	}
}

func TestRecentBudgetRejectsUnusableValues(t *testing.T) {
	for value, want := range map[int]string{0: "must be > 0", -1: "must be > 0", 1 << 40: "too large", 5: "too small"} {
		if _, err := recentBudget("--flag", value, 4); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%d: %v, want %q", value, err, want)
		}
	}
	if got, err := recentBudget("--flag", DefaultUpdateRecentTargetTokens, 4); err != nil || got != DefaultRecentMaxBytes {
		t.Errorf("default budgets differ: %d, %v", got, err)
	}
}
