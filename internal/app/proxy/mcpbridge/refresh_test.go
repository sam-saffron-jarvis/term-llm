package mcpbridge

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/routeconfig"
	"github.com/term-llm/term-llm/internal/app/proxy/secretbox"
	_ "modernc.org/sqlite"
)

func connectedFixture(t *testing.T, handler http.HandlerFunc) (*Controller, Binding) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE callers(id TEXT PRIMARY KEY, revoked INTEGER); INSERT INTO callers VALUES ('first',0),('second',0);` + SchemaV15); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(t.TempDir(), "state-")
	if err != nil {
		t.Fatal(err)
	}
	lease, err := OpenLease(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lease.Close() })
	h := Host{DB: db, Mu: &sync.RWMutex{}, Origin: "https://bridge.example.test", Box: secretbox.New(dir), Lease: lease, Slots: make(chan struct{}, 64), Config: func() routeconfig.Config { return routeconfig.Config{} }, Write: func(ctx context.Context, fn func(*sql.Tx) error) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit()
	}}
	c, err := Open(h, 0, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	c.Client.Transport = newHermeticHostClient(t, map[string]http.Handler{"auth.example.test": handler}).Transport
	view, err := c.draft(t.Context(), input{ID: "test", Label: "Test"}, testMetadata("client_secret_basic"))
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.load(view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.edit(t.Context(), "register", v, input{ClientID: "application", ClientSecret: "old-secret"}); err != nil {
		t.Fatal(err)
	}
	v, err = c.load(view.ID)
	if err != nil {
		t.Fatal(err)
	}
	v.Epoch = newID()
	if err := c.setToken(&v, Token{AccessToken: "old", RefreshToken: "single-use", Scope: "read write", Expiry: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.access(t.Context(), "approve", v, input{Caller: "first"}); err != nil {
		t.Fatal(err)
	}
	b, err := c.binding(v, "first")
	if err != nil {
		t.Fatal(err)
	}
	return c, b
}

func TestRefreshSingleFlightAndStaleRejection(t *testing.T) {
	var calls atomic.Int32
	c, b := connectedFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.FormValue("refresh_token") != "single-use" {
			t.Error("wrong refresh grant")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"access_token":"new","refresh_token":"rotated","scope":"write read","token_type":"Bearer","expires_in":3600}`))
	})
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			target, err := c.acquire(t.Context(), b, false)
			if err != nil || target.AccessToken != "new" {
				t.Error("did not receive rotated token", err)
			}
		})
	}
	wg.Wait()
	c.reject(Target{Binding: b, Revision: 1})
	if _, err := c.acquire(t.Context(), b, false); err != nil || calls.Load() != 1 {
		t.Fatalf("stale rejection or concurrent calls caused another refresh: %v, calls=%d", err, calls.Load())
	}
	v, err := c.load(b.Server)
	if err != nil {
		t.Fatal(err)
	}
	token, err := c.token(v)
	if err != nil || token.RefreshToken != "rotated" || v.Epoch != b.Epoch {
		t.Fatal("rotation not persisted against current grant")
	}
}

func TestRefreshFailuresFenceConsumption(t *testing.T) {
	for _, tc := range []struct {
		name, reply, want string
		code              int
	}{
		{"client", `{"error":"invalid_client"}`, "repair", 401},
		{"grant", `{"error":"invalid_grant"}`, "reconnect", 400},
		{"timeout", `{}`, "reconnect", 504},
		{"scopes", `{"access_token":"x","token_type":"Bearer","expires_in":3600,"scope":"read"}`, "reconnect", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			c, b := connectedFixture(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if calls.Add(1) == 1 {
					w.WriteHeader(tc.code)
					w.Write([]byte(tc.reply))
					return
				}
				if _, secret, _ := r.BasicAuth(); secret != "replacement" {
					t.Error("reused a rejected secret")
				}
				w.Write([]byte(`{"access_token":"accepted","token_type":"Bearer","expires_in":3600}`))
			})
			for range 2 {
				if _, err := c.acquire(t.Context(), b, false); err == nil {
					t.Fatal("unexpected dispatch")
				}
			}
			v, err := c.load(b.Server)
			if err != nil || v.Status != tc.want || calls.Load() != 1 {
				t.Fatalf("got %s with %d sends: %v", v.Status, calls.Load(), err)
			}
			if tc.want != "repair" {
				return
			}
			if err := c.edit(t.Context(), "rotate", v, input{ClientSecret: "replacement"}); err != nil {
				t.Fatal(err)
			}
			if c.valid(b) {
				t.Fatal("repair automatically re-enabled approval")
			}
			if _, err := c.acquire(t.Context(), Binding{Server: b.Server, Epoch: b.Epoch, Registration: b.Registration}, true); err != nil {
				t.Fatal(err)
			}
			if !c.valid(b) || calls.Load() != 2 {
				t.Fatal("verified repair lost same-scope approval")
			}
		})
	}
}

func TestRefreshDoesNotWaitForOrResurrectCaller(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	c, b := connectedFixture(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"access_token":"new","refresh_token":"rotated","token_type":"Bearer","expires_in":3600}`))
	})
	var free sync.Once
	unblock := func() { free.Do(func() { close(release) }) }
	defer unblock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := c.acquire(ctx, b, false); result <- err }()
	select {
	case <-started:
	case <-t.Context().Done():
		t.Fatal("refresh not submitted")
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	c.Mu.Lock()
	v, err := c.load(b.Server)
	if err == nil && v.Refreshing {
		_, err = c.DB.Exec("UPDATE callers SET revoked=1 WHERE id='first'")
	} else {
		err = errors.New("missing pre-send fence")
	}
	done := c.flights[b.Epoch]
	c.Mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	unblock()
	<-done
	if c.valid(b) {
		t.Fatal("revoked caller regained access")
	}
	v, err = c.load(b.Server)
	if err != nil {
		t.Fatal(err)
	}
	token, err := c.token(v)
	if err != nil || token.RefreshToken != "rotated" {
		t.Fatal("client cancellation lost rotation")
	}
}

func TestRefreshConnectFailureBacksOffWithoutLosingGrant(t *testing.T) {
	c, b := connectedFixture(t, func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected token submission") })
	var dials atomic.Int32
	c.Client.Transport = &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("synthetic connection failure")
	}}
	for range 2 {
		if _, err := c.acquire(t.Context(), b, false); err == nil {
			t.Fatal("expired token used")
		}
	}
	v, err := c.load(b.Server)
	if err != nil || dials.Load() != 1 || v.Status != "connected" || v.Refreshing || v.RetryAfter == 0 {
		t.Fatalf("pre-send failure lost connection or retried immediately: %v, %d, %s", err, dials.Load(), v.Status)
	}
}

func TestRefreshRepeatedRejectionAndFailedCommit(t *testing.T) {
	for _, failWrite := range []bool{false, true} {
		t.Run(map[bool]string{false: "reject fresh token", true: "commit failure"}[failWrite], func(t *testing.T) {
			var calls atomic.Int32
			c, b := connectedFixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"access_token":"fresh","token_type":"Bearer","expires_in":3600}`))
			})
			if failWrite {
				write := c.Write
				var writes atomic.Int32
				c.Write = func(ctx context.Context, fn func(*sql.Tx) error) error {
					if writes.Add(1) == 2 {
						return errors.New("synthetic write failure")
					}
					return write(ctx, fn)
				}
			}
			target, err := c.acquire(t.Context(), b, false)
			if failWrite && err == nil {
				t.Fatal("uncommitted token was dispatched")
			}
			if !failWrite {
				if err != nil {
					t.Fatal(err)
				}
				c.reject(target)
			}
			if _, err := c.acquire(t.Context(), b, false); err == nil || calls.Load() != 1 || c.valid(b) {
				t.Fatal("retried consumed refresh or granted access")
			}
			views, err := c.Views()
			if err != nil || len(views) != 1 || views[0].Status != "reconnect" {
				t.Fatal("stale connected projection", err)
			}
			if _, _, next := beginAttempt(t, c, liveOwner()); next.Version == views[0].Version {
				t.Fatal("review did not advance revision")
			}
		})
	}
}
func TestDiscoveryChangesSeparatePinsFromCapabilities(t *testing.T) {
	m := testMetadata("client_secret_basic")
	v := server{Metadata: m, ClientID: "same-app", Origin: "https://bridge.example.test"}
	authority := v.authority()
	v.Scope = "read write extra"
	v.RequireIssuer = !v.RequireIssuer
	if v.authority() != authority || m.destinations() != v.Metadata.destinations() {
		t.Fatal("scope or issuer support change invalidated destination pins")
	}
	v.TokenEndpoint += "/different"
	if v.authority() == authority || m.destinations() == v.Metadata.destinations() {
		t.Fatal("endpoint change did not invalidate authority")
	}
	if scopesChanged("read write", "", "write read") || scopesChanged("", "", "read") || !scopesChanged("read", "", "read write") {
		t.Fatal("incorrect handling of initially unreported scopes")
	}
	for _, origin := range []string{"", "http://localhost:8082", "https://127.0.0.1"} {
		if (&Controller{Host: Host{Origin: origin}}).Unavailable() == "" {
			t.Errorf("allowed non-public callback: %s", origin)
		}
	}
}
