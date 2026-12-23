package proxy

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/costs"
	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/requestmeta"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
)

const openAISpeedCatalogFixture = `{"openai":{"models":{
  "gpt-6.2-sol":{"cost":{"input":2,"output":10,"cache_read":0.1}},
  "gpt-6.2-sol-unknown":{"cost":{"input":2,"output":10,"cache_read":0.1}}
}}}`

func openAISpeedResponse(model, tier string, input int64, writes string) string {
	return fmt.Sprintf(`{"id":"r","status":"completed","model":%q,"service_tier":%q,"usage":{"input_tokens":%d,"input_tokens_details":{"cached_tokens":2000%s},"output_tokens":1000}}`, model, tier, input, writes)
}

func TestMoneyChatGPTRequestedSpeed(t *testing.T) {
	s := testService(t)
	s.pricing = proxyCatalog(t, openAISpeedCatalogFixture)
	route := Route{Name: "home", Upstream: "https://chatgpt.com/backend-api/codex", Account: "family", Billing: "plan", Usage: "auto"}
	cutoff := time.Date(2027, time.March, 1, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, requested, model, pricedTier, reason, source string
		started                                            time.Time
		want                                               int64
	}{
		{"omitted", "", "gpt-6.2-sol", "default", "", "models.dev/openai", cutoff, 26_200},
		{"default", `,"service_tier":"default"`, "gpt-6.2-sol", "default", "came from the request", "models.dev/openai", cutoff, 26_200},
		{"standard", `,"service_tier":"standard"`, "gpt-6.2-sol", "default", "came from the request", "models.dev/openai", cutoff, 26_200},
		{"auto", `,"service_tier":"auto"`, "gpt-6.2-sol", "default", "came from the request", "models.dev/openai", cutoff, 26_200},
		{"fast alias", `,"service_tier":"fast"`, "gpt-6.2-sol", "priority", "came from the request", "Fast", cutoff, 52_400},
		{"priority", `,"service_tier":"priority"`, "gpt-6.2-sol", "priority", "came from the request", "Fast", cutoff, 52_400},
		{"ultrafast promo", `,"service_tier":"ultrafast"`, "gpt-6.2-sol", "ultrafast", "came from the request", "promotion", cutoff.Add(-time.Millisecond), 78_600},
		{"ultrafast list", `,"service_tier":"ultrafast"`, "gpt-6.2-sol", "ultrafast", "came from the request", "list", cutoff, 157_200},
		{"unsupported model despite standard catalog entry", `,"service_tier":"ultrafast"`, "gpt-6.2-sol-unknown", "", `"gpt-6.2-sol-unknown" and service tier "ultrafast"`, "", cutoff, -1},
		{"unsupported model tier", `,"service_tier":"ultrafast"`, "gpt-5.5", "", `"gpt-5.5" and service tier "ultrafast"`, "", cutoff, -1},
		{"invalid request tier", `,"service_tier":"invalid"`, "gpt-6.2-sol", "", "request service tier could not be established", "", cutoff, -1},
	} {
		for _, ws := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ws=%t", tc.name, ws), func(t *testing.T) {
				body := `"model":"requested-not-response-model","input":"PRIVATE"` + tc.requested
				response := openAISpeedResponse(tc.model, "default", 10_000, `,"cache_write_tokens":0`)
				var rec Record
				if ws {
					rec = observeSpeedWebSocket(t, route, body, response, tc.started)
				} else {
					rec = observeSpeedHTTP(t, route, body, response, tc.started)
				}
				if rec.RequestMeta == nil || rec.Usage == nil || rec.Usage.Usage.Tier != "default" || rec.Usage.Usage.Model != tc.model {
					t.Fatalf("missing or rewritten wire evidence: %+v", rec)
				}
				s.finalizeMoney(&rec, route)
				assertPlanActualUnchanged(t, *rec.Money, "included")
				q := rec.Money.APIEquivalent
				if q == nil || q.Model != tc.model || !strings.Contains(q.Reason, tc.reason) {
					t.Fatalf("comparison or its evidence missing: %+v", q)
				}
				if tc.want < 0 {
					if q.Kind != "unpriced" || q.Amount != nil {
						t.Fatalf("unsupported tariff guessed: %+v", q)
					}
				} else if q.Kind != "estimated" || q.Amount == nil || *q.Amount != tc.want || q.Rate == nil || q.Rate.Tier != tc.pricedTier || !strings.Contains(q.Source, tc.source) || q.AsOf == "" {
					t.Fatalf("comparison: %+v; want %d micros (%s)", q, tc.want, tc.pricedTier)
				}
			})
		}
	}
}

func observeSpeedHTTP(t *testing.T, route Route, body, response string, started time.Time) Record {
	t.Helper()
	req := httptest.NewRequest("POST", route.Upstream+"/responses", strings.NewReader("{"+body+"}"))
	req.Header.Set("Content-Type", "application/json")
	o := requestmeta.New(req.Body, req.Context(), req.Method, req.URL.Path, "/responses", "", route.Upstream, req.Header, req.ContentLength)
	if _, err := io.Copy(io.Discard, o); err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	meta := o.Finalize()
	rec := Record{Started: started.UnixMilli(), Ended: started.Add(time.Minute).UnixMilli(), Outcome: "complete", Status: 200, RequestMeta: &meta}
	resp := &http.Response{Request: req, Header: http.Header{"Content-Type": {"text/event-stream"}}, StatusCode: 200, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"service_tier\":\"auto\"}}\n\ndata: {\"type\":\"response.completed\",\"response\":" + response + "}\n\n"))}
	costs.ObserveResponseUsage(route, resp, &rec)
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	return rec
}

func observeSpeedWebSocket(t *testing.T, route Route, body, response string, started time.Time) Record {
	t.Helper()
	created := observerFrame(1, true, []byte(`{"type":"response.created","response":{"id":"r","service_tier":"auto"}}`))
	completed := observerFrame(1, true, []byte(`{"type":"response.completed","response":`+response+`}`))
	wire := bytes.Clone(append(created, completed...))
	up := &speedTestDuplex{Reader: bytes.NewReader(wire)}
	resp := &http.Response{Request: httptest.NewRequest("GET", route.Upstream+"/responses", nil), StatusCode: 101, Body: up}
	costs.NewUsageObserver(route, resp, nil)
	tap, ok := costs.ResponsesWebSocket(resp.Body, nil)
	if !ok {
		t.Fatal("WebSocket response is not observed")
	}
	duplex := resp.Body.(io.ReadWriteCloser)
	var turns []usagetap.WebSocketTurn
	tap.SetTurnObserver(func(turn usagetap.WebSocketTurn) { turns = append(turns, turn) })
	request := speedClientFrame(`{"type":"response.create",` + body + "}")
	for i := range request {
		if _, err := duplex.Write(request[i : i+1]); err != nil {
			t.Fatal(err)
		}
	}
	got, err := io.ReadAll(duplex)
	if err != nil || !bytes.Equal(got, wire) || !bytes.Equal(up.written.Bytes(), request) {
		t.Fatalf("observation changed wire bytes: %v", err)
	}
	if err := duplex.Close(); err != nil {
		t.Fatal(err)
	}
	if len(turns) != 1 || turns[0].RequestedAt.IsZero() || turns[0].RequestedAt.After(turns[0].Started) {
		t.Fatalf("missing correlated request time: %+v", turns)
	}
	turn := turns[0]
	// Inject observation times either side of the cutoff. The provider started
	// and completed after the cutoff in the promo case (e.g. queued work).
	turn.RequestedAt, turn.Started, turn.Ended = started, started.Add(time.Second), started.Add(time.Minute)
	rec := webSocketTurnRecord(Record{ID: "connection"}, turn)
	if rec.Started != started.UnixMilli() {
		t.Fatal("turn lost request start time", rec)
	}
	return rec
}

type speedTestDuplex struct {
	*bytes.Reader
	written bytes.Buffer
}

func (d *speedTestDuplex) Write(p []byte) (int, error) { return d.written.Write(p) }
func (d *speedTestDuplex) Close() error                { return nil }

func speedClientFrame(message string) []byte {
	key := [4]byte{11, 22, 33, 44}
	frame := []byte{0x81, 0x80 | byte(len(message))}
	if len(message) >= 65536 {
		frame[1] = 0x80 | 127
		frame = binary.BigEndian.AppendUint64(frame, uint64(len(message)))
	} else if len(message) >= 126 {
		frame[1] = 0x80 | 126
		frame = binary.BigEndian.AppendUint16(frame, uint16(len(message)))
	}
	frame = append(frame, key[:]...)
	for i := range len(message) {
		frame = append(frame, message[i]^key[i%4])
	}
	return frame
}

func TestMoneyOpenAIResponseSpeed(t *testing.T) {
	s := testService(t)
	s.pricing = proxyCatalog(t, openAISpeedCatalogFixture)
	route := Route{Name: "key-route", Upstream: "https://api.openai.com/v1", Billing: "pay_as_you_go", Usage: "auto"}
	started := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, responseTier, model, writes, kind, tier, reason string
		input, want                                           int64
	}{
		{"ramp downgraded", "default", "gpt-6.2-sol", "", "estimated", "default", "", 10_000, 26_200},
		{"priority", "priority", "gpt-6.2-sol", `,"cache_write_tokens":0`, "estimated", "priority", "", 10_000, 52_400},
		{"fast alias", "fast", "gpt-6.2-sol", `,"cache_write_tokens":0`, "estimated", "priority", "", 10_000, 52_400},
		{"not requested but processed ultrafast", "ultrafast", "gpt-6.2-sol", `,"cache_write_tokens":0`, "estimated", "ultrafast", "", 10_000, 78_600},
		{"unknown writes yield a floor", "priority", "gpt-6.2-sol", "", "estimated_floor", "priority", "excludes any cache-write premium", 10_000, 52_400},
		{"write count with unknown TTL", "priority", "gpt-6.2-sol", `,"cache_write_tokens":4000`, "estimated_floor", "priority", "TTL is not reported", 10_000, 56_400},
		{"threshold inclusive of reads and writes", "priority", "gpt-6.2-sol", `,"cache_write_tokens":0`, "estimated", "priority", "", 272_000, 1_100_400},
		{"long whole request including cache writes", "priority", "gpt-6.2-sol", `,"cache_write_tokens":4000`, "estimated_floor", "priority", "TTL is not reported", 272_001, 2_198_808},
		{"unpublished long context", "priority", "gpt-5.5", "", "unpriced", "", "No published long-context rate", 272_001, -1},
		{"inconsistent cache split", "priority", "gpt-6.2-sol", `,"cache_write_tokens":9000`, "unmeasured", "", "Usage not reported", 10_000, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := observeSpeedHTTP(t, route, `"service_tier":"priority"`, openAISpeedResponse(tc.model, tc.responseTier, tc.input, tc.writes), started)
			s.finalizeMoney(&rec, route)
			m := rec.Money
			if m.Kind != tc.kind || m.Billing != "pay_as_you_go" || m.APIEquivalent != nil || !strings.Contains(m.Reason, tc.reason) {
				t.Fatalf("direct money: %+v", m)
			}
			if tc.want < 0 {
				if m.Amount != nil {
					t.Fatalf("guess priced: %+v", m)
				}
			} else if m.Amount == nil || *m.Amount != tc.want || m.Rate == nil || m.Rate.Tier != tc.tier {
				if m.Amount != nil {
					t.Logf("amount = %d", *m.Amount)
				}
				t.Fatalf("direct money: %+v; want %d micros (%s)", m, tc.want, tc.tier)
			}
		})
	}
}

func TestMoneyChatGPTHTTPRequiresObservedResponsesRequest(t *testing.T) {
	s := testService(t)
	s.pricing = proxyCatalog(t, openAISpeedCatalogFixture)
	route := Route{Name: "home", Upstream: "https://chatgpt.com/backend-api/codex", Account: "family", Billing: "plan", Usage: "auto"}
	for _, tc := range []struct {
		name, body string
		mutate     func(*testing.T, *Record)
		priced     bool
	}{
		{"missing metadata", `"model":"gpt-6.2-sol"`, func(_ *testing.T, rec *Record) { rec.RequestMeta = nil }, false},
		{"invalid metadata with tier", `"temperature":false,"service_tier":"priority"`, func(t *testing.T, rec *Record) {
			if rec.RequestMeta.State != "invalid" || rec.RequestMeta.ServiceTier != "priority" {
				t.Fatalf("fixture should retain a tier in an invalid request: %+v", rec.RequestMeta)
			}
		}, false},
		{"wrong protocol with tier", `"service_tier":"priority"`, func(_ *testing.T, rec *Record) { rec.RequestMeta.Protocol = "chat_completions" }, false},
		{"observed omission prices Standard, not response tier", `"model":"gpt-6.2-sol"`, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			responseTier := "default"
			if tc.priced {
				responseTier = "priority"
			}
			rec := observeSpeedHTTP(t, route, tc.body, openAISpeedResponse("gpt-6.2-sol", responseTier, 10_000, ""), time.Now())
			if tc.mutate != nil {
				tc.mutate(t, &rec)
			}
			s.finalizeMoney(&rec, route)
			assertPlanActualUnchanged(t, *rec.Money, "included")
			q := rec.Money.APIEquivalent
			if tc.priced {
				if q.Kind != "estimated" || q.Amount == nil || *q.Amount != 26_200 || q.Rate.Tier != "default" {
					t.Fatalf("standard price lost: %+v", q)
				}
			} else if q.Kind != "unpriced" || q.Amount != nil || !strings.Contains(q.Reason, "request service tier could not be established") {
				t.Fatalf("untrusted tier priced: %+v", q)
			}
		})
	}
}

func TestMoneyChatGPTWebSocketPricesTurnsAfterSkippedClientMessage(t *testing.T) {
	s := testService(t)
	s.pricing = proxyCatalog(t, openAISpeedCatalogFixture)
	route := Route{Name: "home", Upstream: "https://chatgpt.com/backend-api/codex", Account: "family", Billing: "plan", Usage: "auto"}
	for _, tc := range []struct{ name, input string }{
		{"oversized", `"` + strings.Repeat("x", usagetap.MaxEventBytes) + `"`},
		{"deeply nested", strings.Repeat("[", 65) + `0` + strings.Repeat("]", 65)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := usagetap.NewWebSocket(usagetap.New(usagetap.Responses, usagetap.JSON))
			var got []*pricing.APIEquivalent
			w.SetTurnObserver(func(turn usagetap.WebSocketTurn) {
				if !turn.RequestedAt.IsZero() {
					turn.RequestedAt = time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
				}
				rec := webSocketTurnRecord(Record{ID: "connection"}, turn)
				s.finalizeMoney(&rec, route)
				got = append(got, rec.Money.APIEquivalent)
			})
			for i, tier := range []string{"priority", "priority", "ultrafast"} {
				body := fmt.Sprintf(`{"type":"response.create","service_tier":%q,"input":%s}`, tier, `"small"`)
				if i == 0 {
					body = fmt.Sprintf(`{"type":"response.create","service_tier":%q,"input":%s}`, tier, tc.input)
				}
				wire := speedClientFrame(body)
				for len(wire) > 0 {
					n := min(len(wire), 8192)
					w.FeedClient(wire[:n])
					wire = wire[n:]
				}
				id := fmt.Sprintf(`"r%d"`, i)
				w.Feed(observerFrame(1, true, []byte(`{"type":"response.created","response":{"id":`+id+`}}`)))
				response := strings.Replace(openAISpeedResponse("gpt-6.2-sol", "default", 10_000, `,"cache_write_tokens":0`), `"r"`, id, 1)
				w.Feed(observerFrame(1, true, []byte(`{"type":"response.completed","response":`+response+`}`)))
			}
			w.Finish(true)
			if len(got) != 3 || got[0].Kind != "unpriced" {
				t.Fatalf("expected three turns, with only the first tier unavailable: %+v", got)
			}
			for i, tier := range []string{"priority", "ultrafast"} {
				q := got[i+1]
				if q.Kind != "estimated" || q.Amount == nil || q.Rate.Tier != tier {
					t.Errorf("%s after skipped turn: %+v", tier, q)
				}
			}
		})
	}
}
