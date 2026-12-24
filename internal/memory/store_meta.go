package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/sqliteutil"
)

// MetaMerge selects how CommitMeta combines a value with the stored one.
type MetaMerge string

const (
	MetaReplace MetaMerge = ""     // store the value; an empty value deletes the key
	MetaMaxInt  MetaMerge = "int"  // keep the larger decimal integer
	MetaMaxTime MetaMerge = "time" // keep the later RFC 3339 instant
)

// MetaUpdate is one key change applied by CommitMeta.
type MetaUpdate struct {
	Key   string    `json:"k"`
	Value string    `json:"v,omitempty"`
	Merge MetaMerge `json:"m,omitempty"`
}

// CommitMeta applies every update in one durable transaction. Max merges keep
// shared checkpoints from moving backwards when writers overlap. The connection
// syncs its commit because callers order these rows against file replacements.
func (s *Store) CommitMeta(ctx context.Context, updates ...MetaUpdate) (err error) {
	if len(updates) == 0 {
		return nil
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get meta connection: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA synchronous=FULL`); err != nil {
		return fmt.Errorf("make meta commit durable: %w", err)
	}
	defer func() {
		_, resetErr := conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA synchronous=NORMAL`)
		if err == nil && resetErr != nil {
			err = fmt.Errorf("restore meta connection: %w", resetErr)
		}
	}()
	return sqliteutil.WithImmediateConnTx(ctx, conn, func() error {
		for _, update := range updates {
			if err := applyMetaUpdate(ctx, conn, update); err != nil {
				return fmt.Errorf("commit meta %s: %w", update.Key, err)
			}
		}
		return nil
	})
}

func applyMetaUpdate(ctx context.Context, conn *sql.Conn, update MetaUpdate) error {
	if strings.TrimSpace(update.Key) == "" {
		return errors.New("meta key is required")
	}
	if update.Merge == MetaReplace && update.Value == "" {
		_, err := conn.ExecContext(ctx, `DELETE FROM memory_meta WHERE key = ?`, update.Key)
		return err
	}
	if update.Merge != MetaReplace {
		var stored string
		err := conn.QueryRowContext(ctx, `SELECT value FROM memory_meta WHERE key = ?`, update.Key).Scan(&stored)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if newer, err := update.advances(stored); err != nil || !newer {
			return err
		}
	}
	_, err := conn.ExecContext(ctx, `
		INSERT INTO memory_meta(key, value) VALUES(?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, update.Key, update.Value)
	return err
}

// advances reports whether the update is ahead of stored. Readers already treat
// a malformed stored checkpoint as absent, so it never blocks a valid one.
func (u MetaUpdate) advances(stored string) (bool, error) {
	stored = strings.TrimSpace(stored)
	switch u.Merge {
	case MetaMaxInt:
		next, err := strconv.Atoi(u.Value)
		if err != nil {
			return false, err
		}
		current, err := strconv.Atoi(stored)
		return err != nil || next > current, nil
	case MetaMaxTime:
		next, err := time.Parse(time.RFC3339, u.Value)
		if err != nil {
			return false, err
		}
		current, err := time.Parse(time.RFC3339, stored)
		return err != nil || next.After(current), nil
	default:
		return false, fmt.Errorf("unknown meta merge %q", u.Merge)
	}
}
