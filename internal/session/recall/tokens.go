package recall

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// References survive restarts. They address a row in either the bound chat
// (empty s) or a named chat. The reader always checks access separately.
type reference struct {
	SessionID string `json:"s,omitempty"`
	ID        int64  `json:"i"`
	Offset    int    `json:"o,omitempty"`
	Digest    string `json:"d"`
}

var encoding = base64.RawURLEncoding.Strict()

func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return encoding.EncodeToString(sum[:12])
}

func makeRef(sessionID string, m row, text string, offset int) string {
	data, _ := json.Marshal(reference{sessionID, m.ID, offset, digest(text)})
	return "r_" + encoding.EncodeToString(data)
}

func parseRef(s string) (reference, bool) {
	var ref reference
	value, ok := strings.CutPrefix(s, "r_")
	if !ok || len(value) > 4096 {
		return ref, false
	}
	data, err := encoding.DecodeString(value)
	return ref, err == nil && json.Unmarshal(data, &ref) == nil && ref.ID > 0 && ref.Offset >= 0 && ref.Digest != ""
}

func (r reference) matches(m row, text string) bool {
	return r.ID == m.ID && r.Offset >= 0 && r.Offset < len(text) && utf8.RuneStart(text[r.Offset]) && r.Digest == digest(text)
}

// Cursors carry only paging state, not message bodies or authority. Authenticate
// them per process, caller and tool so they can't smuggle unvalidated offsets
// or arguments. After a restart callers reopen a durable ref or repeat a search.
var cursorKey = newCursorKey()

func newCursorKey() []byte {
	k := make([]byte, 32)
	rand.Read(k)
	return k
}

func cursorMAC(a Access, tool string, data []byte) []byte {
	h := hmac.New(sha256.New, cursorKey)
	prefix, _ := json.Marshal([]string{a.StoreIdentity, tool, a.SessionID})
	h.Write(prefix)
	h.Write(data)
	return h.Sum(nil)[:16]
}

func encodeCursor(a Access, tool string, state any) string {
	data, err := json.Marshal(state)
	if err != nil {
		return ""
	}
	return "c_" + encoding.EncodeToString(append(data, cursorMAC(a, tool, data)...))
}

func decodeCursor(a Access, tool, token string, dst any) bool {
	s, ok := strings.CutPrefix(token, "c_")
	if !ok || len(s) > 16384 {
		return false
	}
	raw, err := encoding.DecodeString(s)
	if err != nil || len(raw) <= 16 {
		return false
	}
	data, mac := raw[:len(raw)-16], raw[len(raw)-16:]
	return hmac.Equal(mac, cursorMAC(a, tool, data)) && json.Unmarshal(data, dst) == nil
}
