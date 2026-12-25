package proxy

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/moneytimeline"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestTimelineCustomAPI(t *testing.T) {
	s := testService(t)
	now := time.Now().UTC()
	date := func(n int) string { return now.AddDate(0, 0, n).Format(time.DateOnly) }
	at, err := time.Parse(time.DateOnly, date(-5))
	must.NoErr(t, err)
	insertTimelineEvidence(t, s, "retained", at, timelineCharge("USD", 13))
	insertTimelineEvidence(t, s, "next-midnight", at.Add(48*time.Hour), timelineCharge("USD", 93))
	get := func(q string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.timelineAPI(w, httptest.NewRequest("GET", "/_proxy/api/timeline?timezone=UTC&range=custom&"+q, nil))
		return w
	}
	for _, q := range []string{"from=2026-2-01&to=" + date(0), "from=2026-02-30&to=" + date(0), "from=" + date(0) + "&to=" + date(-1), "from=" + date(0) + "&to=" + date(1), "from=" + date(-400) + "&to=" + date(0) + "&grain=day", "from=" + date(0) + "&to=" + date(0) + "&grain=week", "from=" + date(-1), "from=" + date(0) + "&from=" + date(0) + "&to=" + date(0)} {
		if w := get(q); w.Code != 400 {
			t.Errorf("%q: %d %s", q, w.Code, w.Body)
		}
	}
	for _, tc := range []struct {
		from, to        int
		grain, override string
		count           int
	}{{-5, -4, "day", "", 2}, {-399, 0, "day", "day", 400}, {-399, 0, "week", "", 0}, {-5, -5, "hour", "", 24}} {
		q := url.Values{"from": {date(tc.from)}, "to": {date(tc.to)}}
		if tc.override != "" {
			q.Set("grain", tc.override)
		}
		w := get(q.Encode())
		if w.Code != 200 {
			t.Fatalf("%s: %s", q.Encode(), w.Body)
		}
		var got moneytimeline.Response
		must.NoErr(t, json.Unmarshal(w.Body.Bytes(), &got))
		if got.From != date(tc.from) || got.To != date(tc.to) || got.Grain != tc.grain || got.HistoryStart == nil || !got.HistoryStart.Equal(at) || (tc.count > 0 && len(got.Buckets) != tc.count) {
			t.Fatalf("unexpected metadata: %+v", got)
		}
		if tc.grain == "week" {
			for _, b := range got.Buckets[1:] {
				if b.Start.Weekday() != time.Monday {
					t.Fatal("week not Monday aligned")
				}
			}
		}
		if tc.to == -4 && (len(got.Buckets[1].Series) != 0 || !got.End.Equal(at.Add(48*time.Hour))) {
			t.Fatal("historical range included next midnight")
		}
	}
}
