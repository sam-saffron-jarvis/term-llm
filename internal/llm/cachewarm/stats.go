package cachewarm

import (
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// recordName is the core.SessionRecords entry with a session's Stats.
const recordName = "prompt_cache_keepalive"

// Stop says why a batch sends nothing more.
type Stop string

const (
	StopTools    Stop = "tools_finished"
	StopLimit    Stop = "limit"
	StopBudget   Stop = "budget" // another request would reach the estimated extra cost of a miss
	StopMiss     Stop = "miss"
	StopFailed   Stop = "failed"
	StopQuestion Stop = "question"
	StopLate     Stop = "late"
)

// Batch describes the keepalive of one tool batch. Costs are estimates from API
// list prices.
type Batch struct {
	Started     time.Time     `json:"started"`
	Ended       time.Time     `json:"ended,omitzero"`
	Model       string        `json:"model"`
	Interval    time.Duration `json:"interval"`
	Due         time.Time     `json:"-"` // of the next request, while waiting for it
	Asking      bool          `json:"-"` // held while a person answers
	Requests    int           `json:"requests"`
	MaxRequests int           `json:"max_requests"`
	Unpriced    int           `json:"unpriced,omitempty"` // requests without a known cost
	SpentUSD    float64       `json:"spent_usd"`
	MissUSD     float64       `json:"miss_usd,omitempty"` // 0 without prices
	Stopped     Stop          `json:"stopped,omitempty"`
}

// Stats are a session's totals and last batch that did something. They are kept
// in its session records.
type Stats struct {
	SessionID string  `json:"session_id"` // branches inherit records
	Requests  int     `json:"requests"`
	Unpriced  int     `json:"unpriced,omitempty"`
	SpentUSD  float64 `json:"spent_usd"`
	Last      *Batch  `json:"last,omitempty"`
	Current   *Batch  `json:"-"` // from a Tracker, while tools run
}

// LoadStats reads what earlier batches of a session did. Without a record of
// its own, a session has empty Stats and no error.
func LoadStats(records core.SessionRecords, sessionID string) (Stats, error) {
	var stats Stats
	found, err := records.Read(sessionID, recordName, &stats)
	if err != nil || !found || stats.SessionID != sessionID {
		stats = Stats{SessionID: sessionID}
	}
	return stats, err
}

// add replaces the last batch, which can be an earlier state of the same one.
func (s *Stats) add(batch Batch) {
	if last := s.Last; last != nil && last.Started.Equal(batch.Started) {
		s.Requests -= last.Requests
		s.Unpriced -= last.Unpriced
		s.SpentUSD -= last.SpentUSD
	}
	s.Requests += batch.Requests
	s.Unpriced += batch.Unpriced
	s.SpentUSD += batch.SpentUSD
	s.Last = &batch
}

// Tracker knows the batch an engine is waiting for. The zero value is ready.
type Tracker struct {
	mu   sync.Mutex
	turn *Turn
}

func (k *Tracker) start(turn *Turn) {
	if k != nil {
		k.mu.Lock()
		defer k.mu.Unlock()
		k.turn = turn
	}
}

func (k *Tracker) stop(turn *Turn) {
	if k != nil {
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.turn == turn {
			k.turn = nil
		}
	}
}

// Current returns the state of the session's running batch, or nil.
func (k *Tracker) Current(sessionID string) *Batch {
	k.mu.Lock()
	turn := k.turn
	k.mu.Unlock()
	if turn == nil || turn.sessionID != sessionID {
		return nil
	}
	batch := turn.snapshot()
	return &batch
}

func (t *Turn) snapshot() Batch {
	prices := t.prices()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.budget.prices = prices
	batch := t.batch
	batch.MissUSD = t.budget.miss()
	batch.Asking = t.humanWaits > 0
	if batch.Stopped == "" && batch.Requests == 0 && t.budget.exhausted() {
		batch.Stopped = StopBudget // decided when the first request is due
	}
	if batch.Asking || batch.Stopped != "" {
		batch.Due = time.Time{}
	}
	return batch
}

// save keeps the batch for later, also in the middle in case the process ends.
// It would rather lose a batch than the totals it can't read.
func (t *Turn) save() {
	records := core.SessionRecords{Store: t.host.Records}
	stats, err := LoadStats(records, t.sessionID)
	if err != nil {
		return
	}
	stats.add(t.snapshot())
	records.Save(t.sessionID, recordName, stats)
}
