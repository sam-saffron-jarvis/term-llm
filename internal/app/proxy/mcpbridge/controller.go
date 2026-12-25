package mcpbridge

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/requesthistory"
	"github.com/term-llm/term-llm/internal/app/proxy/routeconfig"
	"github.com/term-llm/term-llm/internal/app/proxy/secretbox"
	"github.com/term-llm/term-llm/internal/mcp/oauth"
)

// Owner binds a browser attempt to both a specific admin and a live session.
// Lock is called under Mu and serializes publication with session revocation.
type Owner struct {
	ID   string
	Lock func() (unlock func(), valid bool)
}

// Host is the small part of the proxy shared with MCP. Write must provide a
// durable transaction. Config and CreateCaller are called only under Mu.
type Host struct {
	Mu           *sync.RWMutex
	DB           *sql.DB
	Lease        *Lease
	Box          *secretbox.Box
	Origin       string
	FileMode     bool
	Config       func() routeconfig.Config
	Write        func(context.Context, func(*sql.Tx) error) error
	CreateCaller func(context.Context, *sql.Tx, string) (id, token string, err error)
	Caller       func(token string) (id, name string, err error)
	Slots        chan struct{}
	Start        func(context.Context, *requesthistory.Record) error
	Finish       func(requesthistory.Record) error
	ReadJSON     func(http.ResponseWriter, *http.Request, any, int64) bool
	Reply        func(http.ResponseWriter, int, any)
}

type Controller struct {
	Host
	Client   *http.Client
	forward  *Forwarder
	present  atomic.Bool
	attempts map[string]*attempt
	flights  map[string]chan struct{}
	capacity chan struct{}
	ctx      context.Context
	stop     context.CancelFunc
	wg       sync.WaitGroup
}

func Open(h Host, maxBody int64, timeout time.Duration) (*Controller, error) {
	// Use a dedicated transport: cloning the proxy's shared Transport freezes
	// its protocol registrations before the native forwarders are initialized.
	transport := &http.Transport{DisableCompression: true, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 15 * time.Second, IdleConnTimeout: 30 * time.Second, MaxIdleConns: 32, MaxIdleConnsPerHost: 8, MaxConnsPerHost: cap(h.Slots), MaxResponseHeaderBytes: 64 << 10}
	client := &http.Client{Transport: oauth.LinkedTransport(transport), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	c := &Controller{Host: h, Client: client, attempts: map[string]*attempt{}, flights: map[string]chan struct{}{}}
	if err := c.recover(); err != nil {
		return nil, err
	}
	c.ctx, c.stop = context.WithCancel(context.Background())
	// Long-lived MCP streams may occupy at most three quarters of the
	// shared admission pool, leaving at least one slot on small deployments.
	c.capacity = make(chan struct{}, max(1, cap(h.Slots)*3/4))
	c.forward = NewForwarder(client, maxBody, timeout, cap(c.capacity))
	return c, nil
}
func (c *Controller) Close() {
	if c == nil {
		return
	}
	c.Mu.Lock()
	c.stop()
	c.forward.Cancel("", "")
	for id := range c.attempts {
		c.drop(id)
	}
	c.Mu.Unlock()
	c.wg.Wait()
	c.Client.CloseIdleConnections()
}
func (c *Controller) begin(r *http.Request) (*http.Request, func(), bool) {
	c.Mu.RLock()
	defer c.Mu.RUnlock()
	if c.ctx.Err() != nil {
		return nil, nil, false
	}
	c.wg.Add(1)
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(c.ctx, cancel)
	return r.WithContext(ctx), func() { stop(); cancel(); c.wg.Done() }, true
}
func (c *Controller) CancelRevoked(caller string) {
	if !c.Present() {
		return
	}
	var active bool
	if c.DB.QueryRow("SELECT EXISTS(SELECT 1 FROM callers WHERE id=? AND revoked=0)", caller).Scan(&active) != nil || !active {
		c.forward.Cancel("", caller)
	}
}
func (c *Controller) Serve(w http.ResponseWriter, r *http.Request) bool {
	if c == nil {
		return false
	}
	callback := strings.HasPrefix(r.URL.Path, "/_proxy/mcp/")
	if !callback && (!c.Present() || !(strings.HasPrefix(r.URL.Path, "/mcp/") || r.URL.Path == "/mcp")) {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
	origin, _ := url.Parse(c.Origin)
	if c.Origin == "" || origin == nil || !strings.EqualFold(origin.Host, r.Host) || r.URL.IsAbs() || r.URL.EscapedPath() != r.URL.Path {
		http.Error(w, "invalid MCP destination", 400)
		return true
	}
	req, done, ok := c.begin(r)
	if !ok {
		http.Error(w, "proxy stopping", 503)
		return true
	}
	defer done()
	if callback {
		c.callback(w, req)
	} else {
		c.dispatch(w, req)
	}
	return true
}
