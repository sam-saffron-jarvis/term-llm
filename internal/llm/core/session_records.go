package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

// SessionRecordStore is durable storage for small records about a session.
type SessionRecordStore interface {
	LoadSessionRecord(ctx context.Context, sessionID, name string) ([]byte, error)
	SaveSessionRecord(ctx context.Context, sessionID, name string, record []byte) error
}

// SessionRecords keeps what the next engine for a session must know to repeat
// its requests, such as after a restart. Providers cache requests by prefix, so
// one difference near the start makes them process the conversation again.
//
// Records outlive undo and compaction and are copied to branches, so readers
// must check them against the messages. Losing one only costs cache hits:
// failures are logged and otherwise ignored. The zero value keeps nothing.
type SessionRecords struct{ Store SessionRecordStore }

const sessionRecordTimeout = 5 * time.Second

// Load decodes a record into value and reports whether there was one.
func (r SessionRecords) Load(sessionID, name string, value any) bool {
	found, err := r.Read(sessionID, name, value)
	return found && err == nil
}

// Read is Load for records that must not be replaced after a failure.
func (r SessionRecords) Read(sessionID, name string, value any) (found bool, err error) {
	if r.Store == nil || strings.TrimSpace(sessionID) == "" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), sessionRecordTimeout)
	defer cancel()
	record, err := r.Store.LoadSessionRecord(ctx, sessionID, name)
	if err == nil && len(record) > 0 {
		err = json.Unmarshal(record, value)
	}
	if err != nil {
		runtimeoutput.Debug("load session record failed", "session_id", sessionID, "record", name, "error", err)
	}
	return len(record) > 0, err
}

// Save replaces a record.
func (r SessionRecords) Save(sessionID, name string, value any) {
	if r.Store == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), sessionRecordTimeout)
	defer cancel()
	record, err := json.Marshal(value)
	if err == nil {
		err = r.Store.SaveSessionRecord(ctx, sessionID, name, record)
	}
	if err != nil {
		runtimeoutput.Debug("save session record failed", "session_id", sessionID, "record", name, "error", err)
	}
}

// PromptID identifies a user message in a record without keeping its text.
func PromptID(message Message) string {
	sum := sha256.Sum256([]byte(MessageText(message)))
	return hex.EncodeToString(sum[:8])
}
