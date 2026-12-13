// Package autotitle bounds background title work across Web clients.
package autotitle

import (
	"context"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/restart"
)

const (
	MaxAttempts = 2
	concurrency = 2
	timeout     = 35 * time.Second
)

// The ordinary first-title probe also runs on later turns. Never let that
// probe swallow a refresh or a stale request block a newer completion.
type flight struct{ id, responseID string }

type attempt struct {
	basis, count int
	refreshID    string
}

// Group shares slots and shutdown between automatic first titles and explicit
// refresh requests. A refresh doesn't spend the first-title retry budget.
type Group struct {
	mu       sync.Mutex
	workers  sync.WaitGroup
	stopping bool
	ctx      context.Context
	cancel   context.CancelFunc
	flights  map[flight]bool
	attempts map[string]attempt
	slots    chan struct{}
}

func (g *Group) Start() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cancel != nil {
		g.cancel()
	}
	g.ctx, g.cancel = context.WithCancel(context.Background())
	g.stopping = false
}

func (g *Group) Stop() {
	g.mu.Lock()
	g.stopping = true
	if g.cancel != nil {
		g.cancel()
	}
	g.mu.Unlock()
	g.Wait()
}

func (g *Group) Wait() { g.workers.Wait() }

func (g *Group) begin(parent context.Context, id, responseID string) (context.Context, func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	key := flight{id, responseID}
	last := g.attempts[id]
	if g.stopping || g.flights[key] || (responseID == "" && last.count >= MaxAttempts) || (responseID != "" && responseID == last.refreshID) {
		return nil, nil
	}
	if g.ctx == nil {
		g.ctx, g.cancel = context.WithCancel(context.Background())
	}
	if g.flights == nil {
		g.flights = make(map[flight]bool)
		g.attempts = make(map[string]attempt)
		g.slots = make(chan struct{}, concurrency)
	}
	g.flights[key] = true
	g.workers.Add(1)
	ctx, cancel := context.WithTimeout(parent, timeout)
	stop := context.AfterFunc(g.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
		g.mu.Lock()
		delete(g.flights, key)
		g.mu.Unlock()
		g.workers.Done()
	}
}

// Schedule runs the initial attempt off the response's critical path.
func (g *Group) Schedule(id string, run func(context.Context)) {
	root, release, err := restart.Default.Root(context.Background())
	if err != nil {
		return
	}
	defer release()
	ctx, done := g.begin(root, id, "")
	if done == nil {
		return
	}
	if err := restart.Default.Go(ctx, func(ctx context.Context) {
		defer done()
		run(ctx)
	}); err != nil {
		done()
	}
}

// Acquire reserves a model turn after eligibility checks, never for an idle
// watch or duplicate completion. The caller owns the release until generation ends.
func (g *Group) Acquire(ctx context.Context, id string, basis int, responseID string) func() {
	g.mu.Lock()
	last := g.attempts[id]
	if responseID == "" {
		if last.count > 0 && basis <= last.basis {
			g.mu.Unlock()
			return nil
		}
		last.count++
		last.basis = basis
	} else {
		last.refreshID = responseID
	}
	g.attempts[id] = last
	g.mu.Unlock()
	select {
	case g.slots <- struct{}{}:
		return func() { <-g.slots }
	case <-ctx.Done():
		return nil
	}
}
