package proxy

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestLyriaInteractionAccountingAndCapture(t *testing.T) {
	const root = "https://generativelanguage.googleapis.com/v1beta"
	const request = `{"model":"lyria-3.5","input":"PRIVATE-PROMPT","store":false}`
	song := strings.Repeat("YWJj", (6<<20)/4)
	response := `{"steps":[{"type":"model_output","content":[{"type":"text","text":"PRIVATE-LYRICS"},{"data":"` + song +
		`","type":"audio","mime_type":"audio/mpeg"}]}],"model":"lyria-3.5","status":"completed","usage":{"total_input_tokens":5,"total_output_tokens":17}}`
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	r := route("gemini-paid", "/gemini-paid/", root, "X-Local", "key")
	r.Usage, r.Billing = "auto", "pay_as_you_go"
	configure(t, s, Config{Routes: []Route{r}}, map[string]material{"key": boundMaterial(t, root, "test-only-key")})
	token := caller(t, s, r.Name)
	stubLyriaUpstream(t, s, request, response)

	for _, capture := range []bool{false, true} {
		t.Run(fmt.Sprintf("capture=%t", capture), func(t *testing.T) {
			if capture {
				enableDebugAdmin(t, s, cookie, csrf)
			}
			req := httptest.NewRequest(http.MethodPost, "/gemini-paid/interactions", strings.NewReader(request))
			req.Header.Set("X-Local", "Local "+token)
			req.Header.Set("Content-Type", "application/json")
			w := webtest.Serve(s.ServeHTTP, req)
			if w.Code != http.StatusOK || w.Body.String() != response {
				t.Fatalf("forwarded reply changed: status=%d, size=%d, want %d", w.Code, w.Body.Len(), len(response))
			}

			id := w.Header().Get("X-Term-LLM-Proxy-Request-ID")
			ledger := adminRequest(s, http.MethodGet, "requests?id="+id, nil, cookie, csrf)
			var page struct{ Requests []Record }
			if err := json.Unmarshal(ledger.Body.Bytes(), &page); err != nil || len(page.Requests) != 1 || strings.Contains(ledger.Body.String(), "PRIVATE-") {
				t.Fatalf("ledger status=%d, size=%d, rows=%d, err=%v", ledger.Code, ledger.Body.Len(), len(page.Requests), err)
			}
			rec := page.Requests[0]
			if rec.Sent != int64(len(request)) || rec.Received != int64(len(response)) {
				t.Fatalf("wire counts = %d in / %d out, want %d / %d", rec.Sent, rec.Received, len(request), len(response))
			}
			if rec.RequestMeta == nil || rec.RequestMeta.Model != "lyria-3.5" || rec.Usage == nil || rec.Usage.Protocol != usagetap.GeminiInteractions || rec.Usage.Usage.Model != "lyria-3.5" || rec.Usage.Usage.Input != 5 {
				t.Fatalf("request or usage evidence missing: %+v, %+v", rec.RequestMeta, rec.Usage)
			}
			if m := rec.ResponseMeta; m == nil || m.Status != "completed" || m.Interaction == nil || m.Interaction.InlineAudioBytes != int64(len(song)) {
				t.Fatalf("response evidence missing: %+v", m)
			}
			if m := rec.Money; m == nil || m.Kind != "estimated" || m.Amount == nil || *m.Amount != 80000 || m.UnitPrice == nil || m.UnitPrice.Quantity != 1 {
				t.Fatalf("per-song estimate missing: %+v", m)
			}
			var raw string
			must.NoErr(t, s.store.db.QueryRow("SELECT data FROM money_history WHERE request_id=?", id).Scan(&raw))
			var saved MoneyRecord
			if err := json.Unmarshal([]byte(raw), &saved); err != nil || saved.Money.UnitPrice == nil || saved.Usage == nil || !saved.Usage.Usage.LyriaCompleted {
				t.Fatalf("missing persisted price evidence: %v", err)
			}
			if !capture {
				return
			}
			desc := adminRequest(s, http.MethodGet, "debug/captures/"+id, nil, cookie, csrf)
			var result struct{ Streams map[string]capturedStream }
			if err := json.Unmarshal(desc.Body.Bytes(), &result); err != nil || desc.Code != http.StatusOK {
				t.Fatalf("capture descriptor status=%d: %v", desc.Code, err)
			}
			if stats := result.Streams["response.body"]; !stats.Truncated || stats.BytesSeen != int64(len(response)) || stats.BytesStored != 4<<20 {
				t.Fatalf("capture stats = %+v", stats)
			}
		})
	}
	day := time.Now().UTC().Truncate(24 * time.Hour).Add(24*time.Hour - time.Nanosecond)
	summary, err := s.moneySummary(context.Background(), day)
	must.NoErr(t, err)
	if totals := summary.Month.Totals; len(totals) != 1 || totals[0].Estimated != 160000 || totals[0].Charged != 0 {
		t.Fatalf("expected two per-song estimates and no charges: %+v", totals)
	}
}

func stubLyriaUpstream(t *testing.T, s *Service, request, response string) {
	t.Helper()
	const host = "generativelanguage.googleapis.com"
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != request || r.Method != http.MethodPost || r.URL.Path != "/v1beta/interactions" || r.Host != host || r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("upstream request was rewritten unexpectedly")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, response)
	}))
	t.Cleanup(up.Close)
	fixtureAddr := up.Listener.Addr().String()
	fixtureHost, _, err := net.SplitHostPort(fixtureAddr)
	must.NoErr(t, err)
	trust := up.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	trust.ServerName = fixtureHost
	s.transport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != host+":443" {
			return nil, fmt.Errorf("unexpected upstream dial: %s", addr)
		}
		return (&tls.Dialer{Config: trust}).DialContext(ctx, network, fixtureAddr)
	}
}
