package proxy

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/sqliteutil"
)

const spendPath = "providers/api/spend-limit"

func spendService(t *testing.T, upstream http.Handler) (*Service, *http.Cookie, string) {
	t.Helper()
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	s := testService(t)
	api := route("api", "/api/", server.URL, "X-Local", "")
	api.SetHeaders = nil
	api.Billing, api.Usage, api.WebSocket = "pay_as_you_go", "auto", true
	other := api
	other.Name, other.LocalPrefix = "other", "/other/"
	configure(t, s, Config{Routes: []Route{api, other}}, nil)
	cookie, csrf := loginAdmin(t, s)
	// One dollar per thousand input tokens, no charge for output.
	rate := MoneyRate{Provider: "api", Model: "test", Currency: "USD", Source: "fixture", AsOf: "2026-01-01", Input: moneyPtr(1_000_000_000), Output: moneyPtr(0), CacheRead: moneyPtr(0), CacheWrite: moneyPtr(0)}
	if rr := adminRequest(s, "PUT", "money", MoneySettings{Rates: []MoneyRate{rate}}, cookie, csrf); rr.Code != 200 {
		t.Fatalf("save prices: %d %s", rr.Code, rr.Body)
	}
	return s, cookie, csrf
}

func spendResponse(w http.ResponseWriter, model string, tokens int) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"id":"response","model":%q,"usage":{"input_tokens":%d,"input_tokens_details":{"cached_tokens":0},"output_tokens":0,"total_tokens":%d}}`, model, tokens, tokens)
}

func setSpendLimit(t *testing.T, s *Service, cookie *http.Cookie, csrf string, period string, micros int64) {
	t.Helper()
	var limit any
	if period != "" {
		limit = map[string]any{"period": period, "limit_micros": micros}
	}
	rr := adminRequest(s, "PUT", spendPath, map[string]any{"revision": s.snap.revision, "spend_limit": limit}, cookie, csrf)
	if rr.Code != 200 {
		t.Fatalf("set limit: %d %s", rr.Code, rr.Body)
	}
}

func TestSpendLimitSharedAdmissionAndRestart(t *testing.T) {
	var hits atomic.Int32
	s, cookie, csrf := spendService(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		spendResponse(w, "test", 5000)
	}))
	a, b := caller(t, s, "api", "other"), caller(t, s, "api")
	send := func(token string, want int) {
		t.Helper()
		rr := call(s, "POST", "/api/responses", "X-Local", token, nil)
		if rr.Code != want {
			t.Fatalf("want %d, got %d %s", want, rr.Code, rr.Body)
		}
		if want == 429 {
			if secs, _ := strconv.Atoi(rr.Header().Get("Retry-After")); secs <= 0 || !strings.Contains(rr.Body.String(), "reset") {
				t.Fatalf("missing reset: %v %s", rr.Header(), rr.Body)
			}
		}
	}
	send(a, 200)
	preview := adminRequest(s, "GET", spendPath+"?period=day", nil, cookie, csrf)
	if preview.Code != 200 || !strings.Contains(preview.Body.String(), `"spent_micros":5000000`) {
		t.Fatalf("preview: %d %s", preview.Code, preview.Body)
	}
	setSpendLimit(t, s, cookie, csrf, "day", 10_000_000)
	send(b, 200)
	send(a, 429)
	send(b, 429)
	send("bad", 401)
	if hits.Load() != 2 || proxyCount(t, s.store, "SELECT count(*) FROM money_history") != 2 {
		t.Fatal("refused traffic reached upstream or added money ledger rows")
	}
	if rr := call(s, "POST", "/other/responses", "X-Local", a, nil); rr.Code != 200 {
		t.Fatalf("unrelated provider blocked: %d %s", rr.Code, rr.Body)
	}
	providers, _ := adminProviderMap(t, s)
	api := providers["api"]
	if !api.SpendLimitEligible || api.SpendLimit == nil || api.SpendLimit.SpentMicros != 10_000_000 || len(api.SpendLimit.Clients) != 2 {
		t.Fatalf("shared spend: %+v", api.SpendLimit)
	}
	if _, err := s.store.db.Exec("DELETE FROM requests"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	s, err = Open(s.opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	send(b, 429)
	cookie, csrf = loginAdmin(t, s)
	setSpendLimit(t, s, cookie, csrf, "month", 10_000_001)
	send(a, 200) // already admitted, may go over
	send(b, 429)
	setSpendLimit(t, s, cookie, csrf, "", 0)
	send(b, 200)
	setSpendLimit(t, s, cookie, csrf, "day", 1_000_000)
	send(a, 429)
}

func TestSpendLimitInFlightAndEdit(t *testing.T) {
	entered, release := make(chan struct{}, 2), make(chan struct{})
	s, cookie, csrf := spendService(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}
		<-release
		spendResponse(w, "test", 1001)
	}))
	token := caller(t, s, "api")
	setSpendLimit(t, s, cookie, csrf, "day", 1_000_000)
	results := make(chan int, 2)
	for range 2 {
		go func() { results <- call(s, "POST", "/api/responses", "X-Local", token, nil).Code }()
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			close(release)
			t.Fatal("should admit both before either finishes")
		}
	}
	// Rebuild while both ledger rows are still pending.
	setSpendLimit(t, s, cookie, csrf, "month", 1_000_000)
	close(release)
	for range 2 {
		if got := <-results; got != 200 {
			t.Fatalf("in-flight request cut off: %d", got)
		}
	}
	if got := call(s, "POST", "/api/responses", "X-Local", token, nil); got.Code != 429 {
		t.Fatalf("next request: %d %s", got.Code, got.Body)
	}
	providers, _ := adminProviderMap(t, s)
	if l := providers["api"].SpendLimit; l.SpentMicros != 2_002_000 || l.Unpriced != 0 {
		t.Fatalf("lost or double-counted completion: %+v", l)
	}
}

func TestSpendLimitMissingPricePausesOnlyBillableCalls(t *testing.T) {
	for _, mode := range []string{"unpriced", "missing usage"} {
		t.Run(mode, func(t *testing.T) {
			s, cookie, csrf := spendService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" || strings.Contains(r.URL.Path, "count"):
					io.WriteString(w, `{}`)
				case r.URL.Query().Has("fail"):
					http.Error(w, "bad input", 400)
				case mode == "unpriced":
					spendResponse(w, "unknown", 100)
				default:
					io.WriteString(w, `{}`)
				}
			}))
			token := caller(t, s, "api")
			setSpendLimit(t, s, cookie, csrf, "day", 1_000_000)
			for _, tc := range []struct {
				method, path string
				want         int
			}{
				{"GET", "models", 200}, {"POST", "responses?fail", 400},
				{"POST", "v1/messages/count_tokens", 200}, {"POST", "models/gemini:countTokens", 200},
				{"POST", "embeddings", 503},
				{"POST", "responses", 200}, {"POST", "responses", 503},
			} {
				rr := call(s, tc.method, "/api/"+tc.path, "X-Local", token, nil)
				if rr.Code != tc.want {
					t.Fatalf("%s: %d %s", tc.path, rr.Code, rr.Body)
				}
			}
			setSpendLimit(t, s, cookie, csrf, "month", 100_000_000)
			providers, _ := adminProviderMap(t, s)
			if l := providers["api"].SpendLimit; l.Unpriced != 1 || l.SpentMicros != 0 {
				t.Fatalf("rebuild: %+v", l)
			}
		})
	}
}

func TestSpendLimitAdminValidationAndPreservation(t *testing.T) {
	s, cookie, csrf := spendService(t, http.NotFoundHandler())
	old := s.snap.revision
	setSpendLimit(t, s, cookie, csrf, "day", 500_000)
	rev := s.snap.revision
	for _, tc := range []struct {
		body any
		want int
	}{
		{map[string]any{"revision": old, "spend_limit": nil}, 409},
		{map[string]any{"revision": rev}, 400},
		{map[string]any{"revision": rev, "spend_limit": map[string]any{"period": "day", "limit_micros": 0}}, 400},
		{map[string]any{"revision": rev, "spend_limit": map[string]any{"period": "month", "limit_micros": -1}}, 400},
		{map[string]any{"revision": rev, "spend_limit": map[string]any{"period": "year", "limit_micros": 2}}, 400},
		{map[string]any{"revision": rev, "spend_limit": map[string]any{"period": "day", "limit_micros": 9007199254740992}}, 400},
		{map[string]any{"revision": rev, "spend_limit": map[string]any{"period": "day", "limit_micros": 1, "caller": "me"}}, 400},
	} {
		if rr := adminRequest(s, "PUT", spendPath, tc.body, cookie, csrf); rr.Code != tc.want || s.snap.revision != rev {
			t.Fatalf("bad edit accepted: %d %s", rr.Code, rr.Body)
		}
	}
	// The route editor does not round-trip any runtime spend fields.
	if rr := adminRequest(s, "PUT", "config", map[string]any{"revision": rev, "routes": s.snap.config.Routes}, cookie, csrf); rr.Code != 200 {
		t.Fatalf("route save: %d %s", rr.Code, rr.Body)
	}
	export := adminRequest(s, "GET", "export", nil, cookie, csrf)
	cfg, err := decodeConfig(export.Body.Bytes())
	if err != nil || cfg.Providers["api"].SpendLimit == nil || cfg.Providers["api"].SpendLimit.LimitMicros != 500_000 || strings.Contains(export.Body.String(), "spent_micros") {
		t.Fatalf("wrong YAML: %s %v", export.Body, err)
	}
	for _, mode := range []string{"plan", "local", "unspecified", "pay_as_you_go"} {
		cfg.Routes[0].Billing = mode
		if mode == "pay_as_you_go" {
			cfg.Routes[0].Usage = "off"
		}
		if _, err := compile(cfg, rev+1, nil); err == nil {
			t.Errorf("accepted unmetered limit: %s", mode)
		}
	}
	s.opts.ConfigFile = "managed.yaml"
	if rr := adminRequest(s, "PUT", spendPath, map[string]any{"revision": s.snap.revision, "spend_limit": nil}, cookie, csrf); rr.Code != 409 {
		t.Fatalf("file mode changed: %d", rr.Code)
	}
}

func TestSpendLimitRenameRetainsCost(t *testing.T) {
	s, cookie, csrf := spendService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { spendResponse(w, "test", 1000) }))
	token := caller(t, s, "api")
	setSpendLimit(t, s, cookie, csrf, "day", 1_000_000)
	if rr := call(s, "POST", "/api/responses", "X-Local", token, nil); rr.Code != 200 {
		t.Fatal(rr.Body)
	}
	for _, pair := range [][2]string{{"api", "work"}, {"work", "renamed"}} {
		rr := adminRequest(s, "PUT", "providers/"+pair[0], map[string]any{"name": pair[1], "revision": s.snap.revision}, cookie, csrf)
		if rr.Code != 200 {
			t.Fatalf("rename: %d %s", rr.Code, rr.Body)
		}
		if got := call(s, "POST", "/api/responses", "X-Local", token, nil); got.Code != 429 {
			t.Fatalf("rename reset cap: %d %s", got.Code, got.Body)
		}
	}
	if got := proxyCount(t, s.store, `SELECT count(*) FROM money_history WHERE route='api'`); got != 1 {
		t.Fatal("rename rewrote history")
	}
}

func TestSpendLimitMigrationV16(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	st := &store{db: db}
	execProxySQL(t, st, schema+removeProxyV16+`PRAGMA user_version=15;
 INSERT INTO money_history VALUES('before',10,'caller','route','{}');
 CREATE TABLE spend_renames(bad TEXT);`)
	if err := st.initialize(); err == nil || proxyCount(t, st, "PRAGMA user_version") != 15 {
		t.Fatal("failed migration advanced marker")
	}
	execProxySQL(t, st, "DROP TABLE spend_renames")
	if err := st.initialize(); err != nil {
		t.Fatal(err)
	}
	got, err := sqliteutil.SchemaSignature(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	want, err := sqliteutil.SchemaSignature(t.Context(), testService(t).store.db)
	if err != nil || !reflect.DeepEqual(got, want) || proxyCount(t, st, `SELECT count(*) FROM money_history WHERE request_id='before' AND data='{}'`) != 1 {
		t.Fatalf("unexpected migration: %v", err)
	}
}

func TestSpendLimitWebSocketTurns(t *testing.T) {
	writes := make(chan int, 1)
	s, cookie, csrf := spendService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		writeServerWSFrame(rw, `{"type":"response.created","response":{"id":"r1","status":"in_progress"}}`)
		writeServerWSFrame(rw, `{"type":"response.completed","response":{"id":"r1","model":"test","status":"completed","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":0},"output_tokens":0,"total_tokens":1000}}}`)
		rw.Flush()
		n, _ := rw.Read(make([]byte, 64))
		writes <- n
	}))
	token := caller(t, s, "api")
	setSpendLimit(t, s, cookie, csrf, "day", 1_000_000)
	server := httptest.NewServer(s)
	defer server.Close()
	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(server.URL, "http://"), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "GET /api/responses HTTP/1.1\r\nHost: local\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nX-Local: Local %s\r\n\r\n", token)
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil || resp.StatusCode != 101 {
		t.Fatalf("upgrade: %v %v", resp, err)
	}
	// The turn ledger runs asynchronously; wait for the completed charge.
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		st := s.spending.active["api"].Status(time.Now(), false)
		if st.SpentMicros == 1_000_000 {
			break
		}
		select {
		case <-deadline.C:
			t.Fatalf("missing turn: %+v", st)
		case <-tick.C:
		}
	}
	if _, err := conn.Write([]byte{0x81, 0x80, 0, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if n := <-writes; n != 0 {
		t.Fatalf("forwarded %d more bytes after reaching the limit", n)
	}
	if rr := call(s, "POST", "/api/responses", "X-Local", token, nil); rr.Code != 429 {
		t.Fatalf("did not share WebSocket spend: %d %s", rr.Code, rr.Body)
	}
}

func TestSpendLimitAcrossProviderRoutesAndTimezone(t *testing.T) {
	s, cookie, csrf := spendService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { spendResponse(w, "test", 1000) }))
	// Exercise two distinct route identities under one canonical provider.
	c := s.snap.config
	for i := range c.Routes {
		c.Routes[i].Provider, c.Routes[i].Profile = "gemini", "gemini"
	}
	c.Routes[1].Profile = "gemini-live"
	second := c.Money.Rates[0]
	second.Provider = "other"
	c.Money.Rates = append(c.Money.Rates, second)
	body := map[string]any{"revision": s.snap.revision, "routes": c.Routes, "providers": map[string]Provider{"gemini": {Label: "Gemini"}}, "money": c.Money}
	if rr := adminRequest(s, "PUT", "config", body, cookie, csrf); rr.Code != 200 {
		t.Fatal(rr.Body)
	}
	token := caller(t, s, "api", "other")
	send := func(name string, want int) {
		t.Helper()
		if rr := call(s, "POST", "/"+name+"/responses", "X-Local", token, nil); rr.Code != want {
			t.Fatalf("%s: %d %s", name, rr.Code, rr.Body)
		}
	}
	send("other", 200)
	body = map[string]any{"revision": s.snap.revision, "spend_limit": map[string]any{"period": "month", "limit_micros": 2_000_000}}
	if rr := adminRequest(s, "PUT", "providers/gemini/spend-limit", body, cookie, csrf); rr.Code != 200 {
		t.Fatal(rr.Body)
	}
	send("api", 200)
	send("other", 429)
	// Alter the timezone without changing which of the above requests belong
	// to this month, even when the test runs close to a month boundary.
	c.Money.Timezone = "Etc/UTC"
	if rr := adminRequest(s, "PUT", "money", c.Money, cookie, csrf); rr.Code != 200 {
		t.Fatal(rr.Body)
	}
	send("api", 429)
	providers, _ := adminProviderMap(t, s)
	if status := providers["gemini"].SpendLimit; status.Timezone != "Etc/UTC" || status.SpentMicros != 2_000_000 {
		t.Fatalf("wrong timezone rebuild: %+v", status)
	}
}

func TestSpendLimitUnavailableHistoryFailsClosed(t *testing.T) {
	s, cookie, csrf := spendService(t, http.NotFoundHandler())
	if _, err := s.store.db.Exec(`INSERT INTO money_history VALUES ('invalid', ?, 'caller', 'api', '{')`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	setSpendLimit(t, s, cookie, csrf, "day", 1_000_000)
	token := caller(t, s, "api", "other")
	if rr := call(s, "POST", "/api/responses", "X-Local", token, nil); rr.Code != 503 {
		t.Fatalf("invalid history allowed dispatch: %d %s", rr.Code, rr.Body)
	}
	if rr := call(s, "POST", "/other/responses", "X-Local", token, nil); rr.Code != 404 {
		t.Fatalf("unrelated provider blocked: %d %s", rr.Code, rr.Body)
	}
}

func TestSpendLimitInFlightWebSocketKeepalive(t *testing.T) {
	startPing := make(chan struct{})
	s, cookie, csrf := spendService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			spendResponse(w, "test", 1000)
			return
		}
		up, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer up.Close()
		_ = up.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, _, err := up.ReadMessage(); err != nil {
			return
		}
		_ = sendEvent(up, `{"type":"response.created","response":{"id":"r1"}}`)
		select {
		case <-startPing:
		case <-r.Context().Done():
			return
		}
		up.SetPongHandler(func(string) error {
			return sendEvent(up, `{"type":"response.completed","response":{"id":"r1","model":"test","status":"completed","usage":{"input_tokens":5,"input_tokens_details":{"cached_tokens":0},"output_tokens":0,"total_tokens":5}}}`)
		})
		_ = up.WriteControl(websocket.PingMessage, []byte("ping"), time.Now().Add(time.Second))
		_, _, _ = up.ReadMessage()
	}))
	token := caller(t, s, "api")
	setSpendLimit(t, s, cookie, csrf, "day", 1_000_000)
	server := httptest.NewServer(s)
	defer server.Close()
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/api/responses", http.Header{"X-Local": {"Local " + token}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	if err := sendEvent(ws, `{"type":"response.create"}`); err != nil {
		t.Fatal(err)
	}
	if err := readUntil(ws, "response.created"); err != nil {
		t.Fatal(err)
	}
	rr := call(s, "POST", "/api/responses", "X-Local", token, nil)
	close(startPing)
	if rr.Code != 200 {
		t.Fatal(rr.Body)
	}
	if err := readUntil(ws, "response.completed"); err != nil {
		t.Fatalf("in-flight turn cut off by pong after hitting cap: %v", err)
	}
}

func TestSpendLimitYAMLOnlyChange(t *testing.T) {
	s, cookie, csrf := spendService(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { spendResponse(w, "test", 1000) }))
	token := caller(t, s, "api")
	setSpendLimit(t, s, cookie, csrf, "day", 2_000_000)
	if rr := call(s, "POST", "/api/responses", "X-Local", token, nil); rr.Code != 200 {
		t.Fatal(rr.Body)
	}
	exported := adminRequest(s, "GET", "export", nil, cookie, csrf).Body.String()
	yaml := strings.Replace(exported, "limit_micros: 2000000", "limit_micros: 1000000", 1)
	preview, body := previewImport(t, s, cookie, csrf, "replace", yaml)
	if !reflect.DeepEqual(preview.Changed, []string{"Provider: api"}) || len(preview.GrantsLost) != 0 {
		t.Fatalf("wrong preview: %+v", preview)
	}
	if rr := adminRequest(s, "POST", "import", body, cookie, csrf); rr.Code != 200 {
		t.Fatal(rr.Body)
	}
	if rr := call(s, "POST", "/api/responses", "X-Local", token, nil); rr.Code != 429 {
		t.Fatalf("imported cap not applied: %d %s", rr.Code, rr.Body)
	}
}

func TestSpendLimitTransientLedgerFailure(t *testing.T) {
	s, cookie, csrf := spendService(t, http.NotFoundHandler())
	setSpendLimit(t, s, cookie, csrf, "day", 1_000_000)
	rec := Record{ID: "synthetic", Started: time.Now().UnixMilli(), Route: "api", Revision: s.snap.revision, CallerID: "one", Money: pendingRequestMoney("pay_as_you_go")}
	if err := s.store.start(t.Context(), &rec); err != nil {
		t.Fatal(err)
	}
	rec.Outcome = "complete"
	rec.Money = &Money{Billing: "pay_as_you_go", Kind: "charged", Amount: moneyPtr(77), Currency: "USD", Source: "fixture", AsOf: "2026-01-01"}
	attempts := 0
	err := s.finishWithSpending(&rec, "api", func() error {
		attempts++
		if attempts == 1 {
			return errors.New("transient ledger failure")
		}
		return s.store.finish(rec)
	})
	if err != nil || attempts != 2 {
		t.Fatalf("terminal write: %v after %d attempts", err, attempts)
	}
	for _, period := range []string{"day", "month"} {
		setSpendLimit(t, s, cookie, csrf, period, 1_000_000)
		providers, _ := adminProviderMap(t, s)
		if l := providers["api"].SpendLimit; l.SpentMicros != 77 || l.Unavailable {
			t.Fatalf("wrong %s totals: %+v", period, l)
		}
	}
}

func TestSpendLimitRenameExistingSocket(t *testing.T) {
	s, cookie, csrf := spendService(t, http.NotFoundHandler())
	allow := s.socketSpendCheck("api", s.snap.revision, true)
	if !allow() {
		t.Fatal("uncapped socket refused")
	}
	if rr := adminRequest(s, "PUT", "providers/api", map[string]any{"name": "new", "revision": s.snap.revision}, cookie, csrf); rr.Code != 200 {
		t.Fatal(rr.Body)
	}
	if _, err := s.store.db.Exec(`INSERT INTO money_history VALUES ('unknown', ?, 'caller', 'new', '{')`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"revision": s.snap.revision, "spend_limit": map[string]any{"period": "day", "limit_micros": 1_000_000}}
	if rr := adminRequest(s, "PUT", "providers/new/spend-limit", body, cookie, csrf); rr.Code != 200 {
		t.Fatal(rr.Body)
	}
	if allow() {
		t.Fatal("old socket missed renamed provider's spending pause")
	}
}

func TestSpendLimitFailedRebuildPreservesRenames(t *testing.T) {
	s, cookie, csrf := spendService(t, http.NotFoundHandler())
	setSpendLimit(t, s, cookie, csrf, "day", 1_000_000)
	rec := Record{ID: "in-flight", Started: time.Now().UnixMilli(), CallerID: "client", Route: "api", Revision: s.snap.revision, Money: pendingRequestMoney("pay_as_you_go")}
	if err := s.store.start(t.Context(), &rec); err != nil {
		t.Fatal(err)
	}
	put := func(path string, fields map[string]any) {
		t.Helper()
		fields["revision"] = s.snap.revision
		if rr := adminRequest(s, "PUT", path, fields, cookie, csrf); rr.Code != 200 {
			t.Fatalf("%s: %d %s", path, rr.Code, rr.Body)
		}
	}
	put("providers/api", map[string]any{"name": "work"})
	// Simulate a failed history read for another provider while an old request
	// is still running. Its terminal write must still find the live counter.
	execProxySQL(t, s.store, `ALTER TABLE spend_renames RENAME TO offline`)
	other := map[string]any{"spend_limit": map[string]any{"period": "month", "limit_micros": 1_000_000}}
	put("providers/other/spend-limit", other)
	execProxySQL(t, s.store, `ALTER TABLE offline RENAME TO spend_renames`)
	if !s.spendStatusLocked("other", time.Now(), false).Unavailable {
		t.Fatal("failed read must pause new limit")
	}
	rec.Outcome = "complete"
	rec.Money = &Money{Kind: "charged", Amount: moneyPtr(1_000_000), Source: "fixture", AsOf: "2026-01-01", Billing: "pay_as_you_go", Currency: "USD"}
	if err := s.finishWithSpending(&rec, "api", func() error { return s.store.finish(rec) }); err != nil {
		t.Fatal(err)
	}
	token := caller(t, s, "work")
	if rr := call(s, "POST", "/api/responses", "X-Local", token, nil); rr.Code != 429 {
		t.Fatalf("lost late charge: %d %s", rr.Code, rr.Body)
	}
	put("providers/work", map[string]any{"label": "Updated"})
	if !s.spendStatusLocked("other", time.Now(), false).Unavailable {
		t.Fatal("unrelated edit retried a failed rebuild")
	}
	put("providers/other/spend-limit", other)
	if s.spendStatusLocked("other", time.Now(), false).Unavailable {
		t.Fatal("explicit save failed to retry")
	}
}

func TestSpendLimitSnapshotCutover(t *testing.T) {
	s, _, _ := spendService(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { spendResponse(w, "test", 1000) }))
	token := caller(t, s, "api", "other")
	send := func(provider string, want int) {
		t.Helper()
		if rr := call(s, "POST", "/"+provider+"/responses", "X-Local", token, nil); rr.Code != want {
			t.Fatalf("%s: %d %s, want %d", provider, rr.Code, rr.Body, want)
		}
	}
	send("api", 200) // $1 finished before the snapshot
	rec := Record{ID: "late", Started: time.Now().UnixMilli(), Route: "api", Revision: s.snap.revision, CallerID: "second", Money: pendingRequestMoney("pay_as_you_go")}
	if err := s.store.start(t.Context(), &rec); err != nil {
		t.Fatal(err)
	}
	// Pause between pinning the WAL snapshot and reading its first history row.
	// Both completions have an eligible start time; only one belongs to the scan.
	previous := s.snap
	next := *previous
	next.config.Providers = maps.Clone(previous.config.Providers)
	p := next.config.Providers["api"]
	p.SpendLimit = &providerplan.SpendLimit{Period: "day", LimitMicros: 2_000_000}
	next.config.Providers["api"] = p
	s.mu.Lock()
	s.snap = &next
	run := s.prepareSpendingLocked(previous)
	s.mu.Unlock()
	if run == nil {
		t.Fatal("missing rebuild")
	}
	finish := sync.OnceFunc(run)
	t.Cleanup(finish)
	// A short rebuild is not a month-long refusal.
	if rr := call(s, "POST", "/api/responses", "X-Local", token, nil); rr.Code != 503 || rr.Header().Get("Retry-After") != "1" {
		t.Fatalf("initializing: %d %v", rr.Code, rr.Header())
	}
	send("other", 200)
	rec.Outcome = "complete"
	rec.Money = &Money{Kind: "charged", Amount: moneyPtr(1_000_000), Currency: "USD", Source: "fixture", AsOf: "2026-01-01", Billing: "pay_as_you_go"}
	if err := s.finishWithSpending(&rec, "api", func() error { return s.store.finish(rec) }); err != nil {
		t.Fatal(err)
	}
	finish()
	send("api", 429)
	st := s.spendStatusLocked("api", time.Now(), true)
	if st.SpentMicros != 2_000_000 || st.Unavailable || len(st.Clients) != 2 || st.Clients["second"] != 1_000_000 {
		t.Fatalf("lost or double-counted a completion: %+v", st)
	}
}

func TestSpendLimitReaderIsolation(t *testing.T) {
	s, cookie, csrf := spendService(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { spendResponse(w, "test", 1000) }))
	token := caller(t, s, "api")
	if rr := call(s, "POST", "/api/responses", "X-Local", token, nil); rr.Code != 200 {
		t.Fatal(rr.Body)
	}

	// Hold every authorization connection. A cold preview must use its own
	// pool, not wait behind or displace a reader needed for live requests.
	s.store.readDB.SetMaxOpenConns(1)
	conn, err := s.store.readDB.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	rr := httptest.NewRecorder()
	s.spendPreview(rr, httptest.NewRequestWithContext(ctx, "GET", "/?period=month", nil), "api")
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"spent_micros":1000000`) {
		t.Fatalf("preview with busy auth pool: %d %s", rr.Code, rr.Body)
	}

	// Overlapping edits must fail closed rather than queue under the config
	// lock. Re-saving when a slot is free must restore the existing charge.
	for range cap(s.store.spendRebuilds) {
		s.store.spendRebuilds <- struct{}{}
	}
	setSpendLimit(t, s, cookie, csrf, "month", 1_000_000)
	if rr := call(s, "POST", "/api/responses", "X-Local", token, nil); rr.Code != 503 {
		t.Fatalf("saturated rebuild: %d %s", rr.Code, rr.Body)
	}
	<-s.store.spendRebuilds
	setSpendLimit(t, s, cookie, csrf, "month", 1_000_000)
	if rr := call(s, "POST", "/api/responses", "X-Local", token, nil); rr.Code != 429 {
		t.Fatalf("retried rebuild: %d %s", rr.Code, rr.Body)
	}
}

func TestSpendLimitMigrationV17(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	st := &store{db: db}
	// The first spending-limit build already stored aliases but had no
	// spend projection. Its existing clean slots must not look like zero.
	execProxySQL(t, st, schema+removeProxyV17+`PRAGMA user_version=16;
 INSERT INTO spend_renames VALUES('old',12,'api');
 INSERT INTO money_rollup VALUES(unixepoch('now')/900-1,'','','','USD',1,'id','',1000000,1,0,0,0,0,10,5,5,0,0,1,0,0,0,1);
 CREATE TABLE spend_rollup(bad TEXT);`)
	if err := st.initialize(); err == nil || proxyCount(t, st, "PRAGMA user_version") != 16 {
		t.Fatal("failed migration advanced marker")
	}
	execProxySQL(t, st, "DROP TABLE spend_rollup")
	if err := st.initialize(); err != nil {
		t.Fatal(err)
	}
	if proxyCount(t, st, "PRAGMA user_version") != 17 || proxyCount(t, st, `SELECT count(*) FROM money_rollup_dirty`) != 1 || proxyCount(t, st, `SELECT count(*) FROM spend_renames WHERE previous='old' AND through_revision=12 AND provider='api'`) != 1 {
		t.Fatal("lost preexisting aliases or did not invalidate an old slot")
	}
	got, err := sqliteutil.SchemaSignature(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	want, err := sqliteutil.SchemaSignature(t.Context(), testService(t).store.db)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("migrated schema does not match fresh schema: %v", err)
	}
}
