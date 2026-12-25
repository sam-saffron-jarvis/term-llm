package mcpbridge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func liveOwner() Owner {
	return Owner{ID: "admin", Lock: func() (func(), bool) { return func() {}, true }}
}

// Simulate an admin and a cross-site callback. Only the Lax cookie is sent on
// the callback. Each submission back to the admin API uses the latest browser
// cookie, just as it would even from a stale tab.
func beginAttempt(t *testing.T, c *Controller, owner Owner) (*http.Request, *http.Request, input) {
	t.Helper()
	v, err := c.load("test")
	must.NoErr(t, err)
	api := httptest.NewRequest("POST", c.Origin+apiPath+"mcp/start", nil)
	rec := httptest.NewRecorder()
	result, err := c.start(rec, api, v, owner)
	must.NoErr(t, err)
	auth := result.(map[string]any)
	u, err := url.Parse(auth["authorization_url"].(string))
	must.NoErr(t, err)
	callback := httptest.NewRequest("GET", v.callback()+"?"+url.Values{"code": {"one"}, "iss": {v.Issuer}, "state": {u.Query().Get("state")}}.Encode(), nil)
	callback.URL.Scheme, callback.URL.Host = "", ""
	for _, cookie := range rec.Result().Cookies() {
		if !cookie.HttpOnly || !cookie.Secure || cookie.Domain != "" {
			t.Fatal("unsafe login cookie")
		}
		switch cookie.Name {
		case browserCookie:
			if cookie.SameSite != http.SameSiteStrictMode || cookie.Path != apiPath {
				t.Fatal("invalid browser binding")
			}
			api.AddCookie(cookie)
		case flowCookie:
			if cookie.SameSite != http.SameSiteLaxMode || cookie.Path != v.callbackPath() {
				t.Fatal("invalid callback binding")
			}
			callback.AddCookie(cookie)
		}
	}
	return api, callback, input{ID: v.id, Version: auth["version"].(int64), Account: "reviewed"}
}
func callbackStatus(c *Controller, r *http.Request) int {
	rec := httptest.NewRecorder()
	c.Serve(rec, r)
	return rec.Code
}
func TestReviewBoundToSpecificAttempt(t *testing.T) {
	c, b := connectedFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"access_token":"candidate","token_type":"Bearer","refresh_token":"renewable","expires_in":3600}`))
	})
	owner := liveOwner()
	api, cb, first := beginAttempt(t, c, owner)
	for _, bad := range []string{"state", "iss", "code", "error", "cookie"} {
		r := cb.Clone(t.Context())
		q := r.URL.Query()
		switch bad {
		case "state", "iss":
			q.Set(bad, "wrong")
		case "cookie":
			r.Header.Del("Cookie")
		default:
			q.Add(bad, "another")
		}
		r.URL.RawQuery = q.Encode()
		if got := callbackStatus(c, r); got != 400 {
			t.Fatalf("%s: %d", bad, got)
		}
	}
	if callbackStatus(c, cb) != 303 || callbackStatus(c, cb) != 400 {
		t.Fatal("callback must be single use")
	}
	must.NoErr(t, c.cancelAttempt(httptest.NewRecorder(), api, first, owner))
	api, cb, second := beginAttempt(t, c, owner)
	if callbackStatus(c, cb) != 303 {
		t.Fatal("second callback failed")
	}
	for _, action := range []string{"confirm", "cancel"} {
		if _, err := c.run(httptest.NewRecorder(), api, action, first, owner); !errors.Is(err, conflict) {
			t.Fatalf("stale %s: %v", action, err)
		}
	}
	if !c.valid(b) {
		t.Fatal("stale tab cleared existing approval")
	}
	must.NoErr(t, must.ErrOf(c.run(httptest.NewRecorder(), api, "confirm", second, owner)))
	if c.valid(b) {
		t.Fatal("approval survived sign-in replacement")
	}
}

// Restarting sign-in, from the same tab or a browser that lost its review
// cookie, replaces the abandoned attempt instead of waiting for it to expire.
func TestRestartSupersedesPendingAttempt(t *testing.T) {
	c, _ := connectedFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"access_token":"candidate","token_type":"Bearer","refresh_token":"renewable","expires_in":3600}`))
	})
	owner := liveOwner()
	sameTab, firstCallback, first := beginAttempt(t, c, owner)
	v, err := c.load("test")
	must.NoErr(t, err)
	must.NoErr(t, must.ErrOf(c.start(httptest.NewRecorder(), sameTab, v, owner)), "same tab restart")
	api, cb, latest := beginAttempt(t, c, owner)
	if callbackStatus(c, firstCallback) != 400 {
		t.Fatal("superseded callback accepted")
	}
	if callbackStatus(c, cb) != 303 {
		t.Fatal("latest callback failed")
	}
	if _, err := c.run(httptest.NewRecorder(), api, "confirm", first, owner); !errors.Is(err, conflict) {
		t.Fatalf("superseded confirm: %v", err)
	}
	must.NoErr(t, must.ErrOf(c.run(httptest.NewRecorder(), api, "confirm", latest, owner)))
}
func TestLoginOwnerRevoked(t *testing.T) {
	c, _ := connectedFixture(t, func(w http.ResponseWriter, r *http.Request) { t.Error("exchanged after logout") })
	owner := liveOwner()
	owner.Lock = func() (func(), bool) { return func() {}, false }
	_, cb, _ := beginAttempt(t, c, owner)
	if callbackStatus(c, cb) != 400 {
		t.Fatal("callback accepted after logout")
	}
}
func TestBlockedDraftAndInterruptedRefreshRecovery(t *testing.T) {
	c, b := connectedFixture(t, func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected network operation") })
	draft, err := c.draft(t.Context(), input{ID: "second", Label: "Same resource"}, testMetadata("client_secret_basic"))
	must.NoErr(t, err)
	v, err := c.load(draft.ID)
	must.NoErr(t, err)
	if err := c.blockChanged(t.Context(), v); err == nil {
		t.Fatal("changed metadata accepted")
	}
	active, err := c.load(b.Server)
	must.NoErr(t, err)
	active.Refreshing = true
	must.NoErr(t, c.Write(context.Background(), func(tx *sql.Tx) error { return save(tx, active, false) }))
	c.Close()
	fresh, err := Open(c.Host, 0, time.Minute)
	must.NoErr(t, err)
	defer fresh.Close()
	views, err := fresh.Views()
	if err != nil || len(views) != 2 || views[0].BlockedReason != "metadata_changed" || views[1].Status != "reconnect" {
		t.Fatalf("recovery: %v, %v", views, err)
	}
	if fresh.valid(b) {
		t.Fatal("interrupted token rotation left authority live")
	}
	must.NoErr(t, must.ErrOf(fresh.DB.Exec("UPDATE mcp_servers SET secret=NULL WHERE id='test'")))
	if err := fresh.recover(); err == nil {
		t.Fatal("lost registered secret was treated as a draft")
	}
}

// The landing page reports what Bridge did with the callback, so a "worked"
// page is never shown for a sign-in the original tab cannot review.
func TestCallbackReportsOutcome(t *testing.T) {
	cases := map[string]struct {
		reply  string
		status int
		query  url.Values
	}{
		"review":   {reply: `{"access_token":"candidate","token_type":"Bearer","refresh_token":"renewable","expires_in":3600}`, status: 200},
		"error":    {reply: `{"error":"invalid_client"}`, status: 401},
		"declined": {query: url.Values{"error": {"access_denied"}}},
	}
	for want, tc := range cases {
		t.Run(want, func(t *testing.T) {
			c, _ := connectedFixture(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.reply))
			})
			_, cb, _ := beginAttempt(t, c, liveOwner())
			if tc.query != nil {
				q := cb.URL.Query()
				q.Del("code")
				for k, v := range tc.query {
					q[k] = v
				}
				cb.URL.RawQuery = q.Encode()
			}
			rec := httptest.NewRecorder()
			c.Serve(rec, cb)
			if loc := rec.Header().Get("Location"); rec.Code != 303 || loc != landing+"?result="+want {
				t.Fatalf("got %d %q", rec.Code, loc)
			}
			page := landingStatus(c, "result="+want)
			if page.Code != 200 || !strings.Contains(page.Body.String(), landingPages[want][0]) {
				t.Fatalf("landing %d", page.Code)
			}
		})
	}
	c, _ := connectedFixture(t, func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected exchange") })
	_, cb, _ := beginAttempt(t, c, liveOwner())
	cb.Header.Del("Cookie")
	rec := httptest.NewRecorder()
	c.Serve(rec, cb)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), landingPages[resultLost][0]) {
		t.Fatalf("rejected callback: %d", rec.Code)
	}
	for _, query := range []string{"result=other", "code=x", "result=review&code=x"} {
		if page := landingStatus(c, query); page.Code != 404 {
			t.Fatalf("%s: %d", query, page.Code)
		}
	}
}

func landingStatus(c *Controller, query string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", c.Origin+landing+"?"+query, nil)
	r.URL.Scheme, r.URL.Host = "", ""
	rec := httptest.NewRecorder()
	c.Serve(rec, r)
	return rec
}

// A tab whose browser lost the review cookie learns that a sign-in exists
// elsewhere instead of silently reverting; other admins learn nothing.
func TestPendingReportsAttemptBoundElsewhere(t *testing.T) {
	c, _ := connectedFixture(t, func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected exchange") })
	owner := liveOwner()
	api, _, in := beginAttempt(t, c, owner)
	pending := func(r *http.Request, o Owner) map[string]any {
		data, _ := json.Marshal(c.pending(r, o))
		var out map[string]any
		json.Unmarshal(data, &out)
		return out
	}
	if got := pending(api, owner); got["status"] != "waiting" {
		t.Fatalf("own browser: %v", got)
	}
	lost := httptest.NewRequest("GET", c.Origin+apiPath+"mcp/pending", nil)
	if got := pending(lost, owner); got["status"] != "none" || got["elsewhere"] != true || got["id"] != in.ID {
		t.Fatalf("lost cookie: %v", got)
	}
	other := owner
	other.ID = "someone-else"
	if got := pending(lost, other); got["status"] != "none" || got["elsewhere"] != nil {
		t.Fatalf("other admin: %v", got)
	}
}
