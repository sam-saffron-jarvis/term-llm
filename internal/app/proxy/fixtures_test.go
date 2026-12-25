package proxy

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/term-llm/term-llm/internal/modelsdev"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// The costs package's tests keep their own copies of these small fixtures.

const observedResponseJSON = `{"type":"response.completed","response":{"id":"r","model":"exact-model","usage":{"input_tokens":12,"input_tokens_details":{"cached_tokens":4},"output_tokens":7,"output_tokens_details":{"reasoning_tokens":2},"total_tokens":19}}}`

func moneyPtr(n int64) *int64 { return &n }

func testMoneyRate() MoneyRate {
	return MoneyRate{Provider: "fixture", Model: "exact", Currency: "USD", Source: "operator fixture", AsOf: "2026-11-01", Input: moneyPtr(2000000), Output: moneyPtr(6000000), CacheRead: moneyPtr(500000), CacheWrite: moneyPtr(3000000)}
}

func assertPlanActualUnchanged(t *testing.T, m Money, kind string) {
	t.Helper()
	if m.Billing != "plan" || m.Kind != kind || m.Amount != nil || m.Currency != "" || m.Source != "" || m.AsOf != "" || m.Rate != nil {
		t.Fatalf("API comparison changed actual billing: %+v", m)
	}
}

func proxyCatalog(t testing.TB, body string) *modelsdev.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
	defer server.Close()
	client := modelsdev.NewClient(t.TempDir(), server.Client())
	client.Endpoint = server.URL
	must.NoErr(t, client.Refresh(context.Background()))
	// The upstream is gone before any request is priced: only the snapshot is used.
	return client
}

func observerFrame(op byte, fin bool, data []byte) []byte {
	b := []byte{op, 0}
	if fin {
		b[0] |= 128
	}
	switch {
	case len(data) < 126:
		b[1] = byte(len(data))
	case len(data) <= 65535:
		b[1] = 126
		b = binary.BigEndian.AppendUint16(b, uint16(len(data)))
	default:
		b[1] = 127
		b = binary.BigEndian.AppendUint64(b, uint64(len(data)))
	}
	return append(b, data...)
}

func usageBedrockChunk(data string) []byte {
	payload, _ := json.Marshal(map[string]string{"bytes": base64.StdEncoding.EncodeToString([]byte(data))})
	return bedrockEventFrame("chunk", payload)
}

func bedrockEventFrame(event string, payload []byte) []byte {
	var headers []byte
	for _, h := range [][2]string{{":message-type", "event"}, {":event-type", event}} {
		headers = append(headers, byte(len(h[0])))
		headers = append(headers, h[0]...)
		headers = append(headers, 7)
		headers = binary.BigEndian.AppendUint16(headers, uint16(len(h[1])))
		headers = append(headers, h[1]...)
	}
	frame := binary.BigEndian.AppendUint32(nil, uint32(16+len(headers)+len(payload)))
	frame = binary.BigEndian.AppendUint32(frame, uint32(len(headers)))
	frame = binary.BigEndian.AppendUint32(frame, crc32.ChecksumIEEE(frame))
	frame = append(frame, headers...)
	frame = append(frame, payload...)
	return binary.BigEndian.AppendUint32(frame, crc32.ChecksumIEEE(frame))
}
