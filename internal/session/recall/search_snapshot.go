package recall

import (
	"container/list"
	"sync"
	"sync/atomic"
)

// FTS5's BM25 uses global corpus statistics, even for a scoped MATCH. A new
// tool result can change the scores (and order) of old messages, so neither a
// score seek key nor an offset into a fresh ranking is a safe continuation.
// Keep a small, immutable snapshot of the candidate IDs in rank order. Only
// IDs and the search parameters are retained; payloads and authority are
// loaded anew in each request. Eviction makes a cursor explicitly stale.
const searchSnapshotLimit = 64

type searchCandidate struct {
	id        int64
	group     int
	listingID string // sessions use text IDs; their internal SQLite rowid is not durable
}

type searchSnapshot struct {
	id         uint64
	config     searchConfig
	access     Access
	candidates []searchCandidate
	groups     int
	truncated  bool
}

var searchSnapshotID atomic.Uint64

var searchSnapshots struct {
	sync.Mutex
	order   list.List
	entries map[uint64]*list.Element
}

func searchSaveSnapshot(s *searchSnapshot) {
	c := &searchSnapshots
	c.Lock()
	defer c.Unlock()
	if c.entries == nil {
		c.entries = make(map[uint64]*list.Element)
	}
	if c.order.Len() == searchSnapshotLimit {
		old := c.order.Back()
		delete(c.entries, old.Value.(*searchSnapshot).id)
		c.order.Remove(old)
	}
	c.entries[s.id] = c.order.PushFront(s)
}

func searchLoadSnapshot(id uint64, a Access) *searchSnapshot {
	c := &searchSnapshots
	c.Lock()
	defer c.Unlock()
	e := c.entries[id]
	if e == nil {
		return nil
	}
	s := e.Value.(*searchSnapshot)
	if s.access != a {
		return nil
	}
	c.order.MoveToFront(e)
	return s
}
