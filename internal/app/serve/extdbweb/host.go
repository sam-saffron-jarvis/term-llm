// Package extdbweb owns the lifetime and wire contract of enabled extension
// databases. It never accepts paths, SQL text or a caller-supplied store ID.
package extdbweb

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"path/filepath"
	"sync"

	"github.com/term-llm/term-llm/internal/appdata"
	"github.com/term-llm/term-llm/internal/extensions"
	"github.com/term-llm/term-llm/internal/extensions/extdb"
	"github.com/term-llm/term-llm/internal/session"
)

// Host has one lazy slot per database in the active snapshot. The serve host
// holds its extension read lock across Call and its write lock across Reset.
type Host struct{ slots sync.Map }
type slot struct {
	generation string
	files      map[string][]byte
	once       sync.Once
	db         *extdb.DB
	err        error
}

// Reset drains the previous snapshot after a successful rescan or on shutdown.
func (h *Host) Reset() {
	h.slots.Range(func(id, entry any) bool {
		if db := entry.(*slot).db; db != nil {
			if err := db.Close(); err != nil {
				log.Printf("[serve] close extension database %s: %v", id, err)
			}
		}
		return true
	})
	h.slots.Clear()
}

// AddErrors includes lazy activation failures on the next Settings refresh.
func (h *Host) AddErrors(s extensions.Snapshot) {
	for i, e := range s.Entries {
		if v, ok := h.slots.Load(e.ID); ok && v.(*slot).err != nil {
			s.Entries[i].Error = v.(*slot).err.Error() + "; rescan after correcting the problem"
		}
	}
}

type Request struct {
	ID         string         `json:"id"`
	Generation string         `json:"generation"`
	Kind       string         `json:"kind"`
	Name       string         `json:"name"`
	Params     map[string]any `json:"params"`
}

// Decode before taking the snapshot lock. A slow upload must not block reload.
func Decode(w http.ResponseWriter, r *http.Request) (Request, error) {
	var req Request
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return req, err
	}
	if dec.Decode(new(any)) != io.EOF || !extensions.ValidID(req.ID) || req.Name == "" || len(req.Name) > 64 || (req.Kind != "query" && req.Kind != "execute") || len(req.Params) > 64 {
		return req, errors.New("expected one named extension database operation")
	}
	return req, nil
}

func open(ctx context.Context, store session.Store, id string, files map[string][]byte) (*extdb.DB, error) {
	attention, ok := session.AsAttentionStore(store)
	if !ok {
		return nil, errors.New("extension databases require a writable session store")
	}
	key, err := attention.StoreInstanceID(ctx)
	if err != nil || key == "" {
		return nil, errors.New("session store identity unavailable")
	}
	data, err := appdata.GetDataDir()
	if err != nil {
		return nil, err
	}
	// Never use a DB-sourced identifier as a path component verbatim. Prefix
	// the file name because extension IDs can be reserved device names on Windows.
	scope := fmt.Sprintf("%x", sha256.Sum256([]byte(key)))[:24]
	path, err := filepath.Abs(filepath.Join(data, "extension-data", scope, "ext-"+id+".sqlite3"))
	if err != nil {
		return nil, err
	}
	db, err := extdb.Open(ctx, path, files)
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		log.Printf("[serve] extension database %s: %v", id, err)
		return nil, errors.New("could not open extension database; see server log")
	}
	return db, err
}

var stale = errors.New("extension not active in this generation; reload the UI")

// Call returns an HTTP status and a committed result or an error. Bind cached
// handles to the generation too: an old tab must not call new SQL by name.
func (h *Host) Call(ctx context.Context, m *extensions.Manager, store session.Store, r Request) (int, any, error) {
	v, ok := h.slots.Load(r.ID)
	if !ok {
		files, enabled := m.Database(r.Generation, r.ID)
		if !enabled {
			return http.StatusConflict, nil, stale
		}
		v, _ = h.slots.LoadOrStore(r.ID, &slot{generation: r.Generation, files: files})
	}
	s := v.(*slot)
	if s.generation != r.Generation {
		return http.StatusConflict, nil, stale
	}
	s.once.Do(func() { s.db, s.err = open(ctx, store, r.ID, s.files); s.files = nil })
	if s.err != nil {
		if ctx.Err() != nil {
			h.slots.CompareAndDelete(r.ID, s)
		}
		return http.StatusServiceUnavailable, nil, s.err
	}
	if r.Kind == "query" {
		result, err := s.db.Query(ctx, r.Name, r.Params)
		return resultStatus(err), result, err
	}
	changes, err := s.db.Execute(ctx, r.Name, r.Params)
	return resultStatus(err), map[string]int64{"changes": changes}, err
}
func resultStatus(err error) int {
	switch {
	case err == nil:
		return 200
	case errors.Is(err, context.DeadlineExceeded):
		// 408 is for incomplete request uploads, not a server-side execution deadline.
		return http.StatusServiceUnavailable
	default:
		return http.StatusUnprocessableEntity
	}
}
