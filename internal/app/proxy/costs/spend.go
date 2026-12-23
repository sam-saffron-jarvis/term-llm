package costs

import (
	"maps"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/moneytimeline"
	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
)

// SpendStatus describes one calendar period. Clients is copied only for the
// administrator; checking admission never walks or allocates a client list.
type SpendStatus struct {
	Period      string           `json:"period"`
	Timezone    string           `json:"timezone"`
	ResetsAt    time.Time        `json:"resets_at"`
	SpentMicros int64            `json:"spent_micros"`
	Clients     map[string]int64 `json:"clients,omitempty"`
	Unpriced    int              `json:"unpriced,omitempty"`
	Unavailable bool             `json:"unavailable,omitempty"`
	Loading     bool             `json:"-"`
}

// SpendCounter is shared by every client and route of one provider. The
// configured limit is deliberately independent: edits never erase spending.
type SpendCounter struct {
	mu      sync.Mutex
	start   int64
	status  SpendStatus
	loading bool
}

func NewSpendCounter(period string, loc *time.Location, now time.Time) *SpendCounter {
	c := &SpendCounter{status: SpendStatus{Period: period, Timezone: loc.String()}}
	c.reset(now.In(loc))
	return c
}

func (c *SpendCounter) reset(local time.Time) {
	start, reset := moneytimeline.BillingPeriod(local, c.status.Period)
	c.start = start.UnixMilli()
	c.loading = false
	c.status = SpendStatus{Period: c.status.Period, Timezone: c.status.Timezone,
		ResetsAt: reset, Clients: make(map[string]int64)}
}

func (c *SpendCounter) roll(now time.Time) {
	if !now.Before(c.status.ResetsAt) {
		c.reset(now.In(c.status.ResetsAt.Location()))
	}
}

// BeginSeed pauses admission while the frozen snapshot is read. Finishes
// that commit after the snapshot add to this same counter in the meantime.
func (c *SpendCounter) BeginSeed(now time.Time) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.roll(now)
	c.loading = true
	return c.start
}

func (c *SpendCounter) EndSeed(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A period reset during the scan supersedes its history, including errors.
	if c.loading {
		c.loading = false
		c.status.Unavailable = c.status.Unavailable || err != nil
	}
}

func (c *SpendCounter) Status(now time.Time, clients bool) SpendStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.roll(now)
	s := c.status
	s.Clients = nil
	s.Loading = c.loading
	s.Unavailable = s.Unavailable || s.Loading
	if clients && !s.Unavailable {
		s.Clients = maps.Clone(c.status.Clients)
	}
	return s
}

func (c *SpendCounter) Fail() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status.Unavailable = true
}

// Record uses the same frozen USD evidence as Home, never an API equivalent,
// rate lookup or a request estimate. Attribute late finishes to their start.
func (c *SpendCounter) Record(now time.Time, started int64, caller string, row moneytimeline.MoneyRecord) {
	c.Add(now, started, caller, moneytimeline.SpendFor(row))
}

// Add accepts both one live finish and a compacted historical interval.
func (c *SpendCounter) Add(now time.Time, started int64, caller string, amount moneytimeline.SpendEvidence) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.roll(now)
	if started < c.start || started >= c.status.ResetsAt.UnixMilli() {
		return
	}
	s := &c.status
	s.Unpriced += amount.Unpriced
	if amount.Unavailable || amount.Micros < 0 || amount.Micros > pricing.MaxMoneyMicros-s.SpentMicros {
		s.Unavailable = true
		return
	}
	if amount.Micros > 0 {
		s.SpentMicros += amount.Micros
		s.Clients[caller] += amount.Micros
	}
}
