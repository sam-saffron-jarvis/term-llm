package proxy

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/moneytimeline"
)

func (s *Service) timelineLocation(ctx context.Context, loc *time.Location) (*time.Location, error) {
	if loc != nil {
		return loc, nil
	}
	settings, err := s.currentMoneySettings(ctx)
	if err != nil {
		return nil, err
	}
	return time.LoadLocation(settings.Timezone)
}

func (s *Service) timelineAPI(w http.ResponseWriter, r *http.Request) bool {
	return s.timelineAPIAt(w, r, time.Now())
}

func (s *Service) timelineAPIAt(w http.ResponseWriter, r *http.Request, now time.Time) bool {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		fail(w, 400, "Invalid timeline query string")
		return true
	}
	scope, err := moneytimeline.ParseScope(query)
	if err != nil {
		fail(w, 400, err.Error())
		return true
	}
	period, group := cmp.Or(query.Get("range"), "30d"), cmp.Or(query.Get("group"), "total")
	if !moneytimeline.ValidRange(period) || !moneytimeline.ValidGroup(group) {
		fail(w, 400, "Invalid timeline range or grouping")
		return true
	}
	var loc *time.Location
	if zone := query.Get("timezone"); zone != "" {
		loc, err = time.LoadLocation(zone)
		if err != nil || zone == "Local" {
			fail(w, 400, "Invalid timeline timezone")
			return true
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	for _, param := range []string{"range", "from", "to", "grain"} {
		if len(query[param]) > 1 || param != "range" && query.Has(param) && query.Get(param) == "" {
			fail(w, 400, "Invalid timeline parameter: "+param)
			return true
		}
	}
	loc, err = s.timelineLocation(ctx, loc)
	if err != nil {
		fail(w, 503, "Timeline timezone unavailable")
		return true
	}
	selection := moneytimeline.Selection{Range: period, From: query.Get("from"), To: query.Get("to"), Grain: query.Get("grain")}
	chart, err := selection.Calendar(now, loc)
	if err != nil {
		fail(w, 400, err.Error())
		return true
	}
	out, err := moneytimeline.Read(ctx, s.store.readDB, chart, group, scope)
	if errors.Is(err, moneytimeline.ErrWarming) {
		w.Header().Set("Retry-After", "5")
		fail(w, 503, "Timeline history is still being indexed. Try a shorter range or retry in a moment.")
		return true
	}
	if err != nil {
		fail(w, 503, "Timeline unavailable; no missing usage has been assumed to be zero")
		return true
	}
	jsonReply(w, 200, out)
	return true
}

// timelineIntervalAPI explains one bucket of a chart from the same evidence.
func (s *Service) timelineIntervalAPI(w http.ResponseWriter, r *http.Request) bool {
	query, err := moneytimeline.ParseIntervalQuery(r.URL.Query())
	if err != nil {
		fail(w, 400, err.Error())
		return true
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	out, err := moneytimeline.ReadInterval(ctx, s.store.readDB, query)
	if errors.Is(err, moneytimeline.ErrIntervalTooLarge) {
		fail(w, 422, "Too many requests to explain at once. Choose a shorter range or one provider.")
	} else if err != nil {
		fail(w, 503, "Interval details unavailable")
	} else {
		jsonReply(w, 200, out)
	}
	return true
}
