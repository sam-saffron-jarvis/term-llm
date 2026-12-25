package proxy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestPayloadDebugAdminDecodedEventStream(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	enableDebugAdmin(t, s, cookie, csrf)
	first := usageBedrockChunk(`{"type":"content_block_delta","delta":{"text":"<b>Hi!</b>"}}`)
	wire := append(first, usageBedrockChunk(`{"type":"message_delta","usage":{"output_tokens":18}}`)...)
	rec, req := debugRequest("px_events")
	capture := s.beginPayloadCapture(rec, req)
	capture.response(&http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"Application/Vnd.Amazon.Eventstream; charset=utf-8"}, "Content-Encoding": {"identity"}}})
	capture.observe("response.body", wire, true, false, false)
	capture.finish(rec)
	const path = "debug/captures/px_events"
	for _, metadata := range []string{"debug/captures", path} {
		out := adminRequest(s, "GET", metadata, nil, cookie, csrf)
		if out.Code != 200 || !strings.Contains(out.Body.String(), `"response_decoder":"eventstream"`) || strings.Contains(out.Body.String(), "content_block_delta") {
			t.Fatalf("%s: expected decoder hint without body: %d %s", metadata, out.Code, out.Body)
		}
	}
	const body = path + "/response.body"
	const decoded = body + "?view=decoded&limit=125"
	webtest.Status(t, adminRequest(s, "GET", decoded, nil, nil, ""), 401, "unauthenticated preview")
	type page struct {
		Encoding, Content string
		Offset            int
		Total             int `json:"total_bytes"`
		Bytes             int `json:"bytes_returned"`
		Next              int `json:"next_offset"`
	}
	get := func(url string) page {
		t.Helper()
		out := adminRequest(s, "GET", url, nil, cookie, csrf)
		var p page
		if err := json.Unmarshal(out.Body.Bytes(), &p); err != nil || out.Code != 200 || out.Header().Get("Cache-Control") != "no-store" || p.Total != len(wire) {
			t.Fatalf("%s: %d %s, %v", url, out.Code, out.Body, err)
		}
		return p
	}
	p := get(decoded)
	if p.Encoding != "eventstream" || p.Bytes != len(first) || p.Next != len(first) || !strings.Contains(p.Content, `"text": "<b>Hi!</b>"`) || strings.Contains(p.Content, "message_delta") {
		t.Fatalf("decoded first chunk: %+v", p)
	}
	p = get(fmt.Sprintf("%s&offset=%d", decoded, p.Next))
	if p.Next != 0 || p.Offset != len(first) || p.Bytes != len(wire)-len(first) || !strings.Contains(p.Content, `"output_tokens": 18`) {
		t.Fatalf("decoded second chunk: %+v", p)
	}
	if raw := get(body); raw.Encoding != "base64" || raw.Content != base64.StdEncoding.EncodeToString(wire) {
		t.Fatalf("raw capture changed: %+v", raw)
	}
}

func TestPayloadDebugAdminEventStreamEligibility(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	enableDebugAdmin(t, s, cookie, csrf)
	for _, tc := range []struct{ id, media, encoding string }{
		{"px_json", "application/json", ""},
		{"px_lookalike", "application/vnd.amazon.eventstream+json", ""},
		{"px_gzip", "application/vnd.amazon.eventstream", "gzip"},
	} {
		rec, req := debugRequest(tc.id)
		capture := s.beginPayloadCapture(rec, req)
		capture.response(&http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {tc.media}, "Content-Encoding": {tc.encoding}}})
		capture.observe("response.body", usageBedrockChunk(`{"type":"ping"}`), true, false, false)
		capture.finish(rec)
		path := "debug/captures/" + tc.id
		if out := adminRequest(s, "GET", path, nil, cookie, csrf); out.Code != 200 || strings.Contains(out.Body.String(), "response_decoder") {
			t.Fatal(out.Code, out.Body)
		}
		if out := adminRequest(s, "GET", path+"/response.body?view=decoded", nil, cookie, csrf); out.Code != 400 {
			t.Fatalf("%s: decoded non-eventstream body: %d", tc.id, out.Code)
		}
	}
}

func TestEventStreamPreviewRejectsUnverifiedFrames(t *testing.T) {
	good := usageBedrockChunk(`{"type":"message_start"}`)
	bad := usageBedrockChunk(`{"text":"unverified"}`)
	bad[len(bad)-1] ^= 1
	for _, tc := range []struct {
		name, want string
		tail       []byte
	}{
		{"checksum", "checksum", append(bad, usageBedrockChunk(`{"text":"later"}`)...)},
		{"incomplete prelude", "truncated", bad[:2]},
		{"incomplete frame", "truncated", bad[:len(bad)-1]},
		{"unbounded length", "oversized", []byte{255, 255, 255, 255}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := append(bytes.Clone(good), tc.tail...)
			total := int64(len(wire))
			text, next := previewEventStream(bytes.NewReader(wire), 0, total, debugPreviewLimit)
			if next != total || !strings.Contains(text, "message_start") || !strings.Contains(text, tc.want) || !strings.Contains(text, "Raw bytes") || strings.Contains(text, "unverified") || strings.Contains(text, "later") {
				t.Fatalf("unexpected preview after broken frame: %q, next=%d", text, next)
			}
		})
	}
}

func TestEventStreamPreviewPayloads(t *testing.T) {
	wire := bytes.Join([][]byte{
		bedrockEventFrame("chunk", []byte(`{"bytes":"not-base64"}`)),
		usageBedrockChunk("\xff\xff"),
		bedrockEventFrame("metadata", []byte(`{"usage":{"inputTokens":15}}`)),
		usageBedrockChunk("printable ☃\x1b\u202e"),
	}, nil)
	text, next := previewEventStream(bytes.NewReader(wire), 0, int64(len(wire)), debugPreviewLimit)
	for _, want := range []string{"invalid Bedrock chunk", "binary", `event "metadata"`, `"inputTokens": 15`, `printable ☃\x1b\u202e`} {
		if next != int64(len(wire)) || !strings.Contains(text, want) || strings.Contains(text, "not-base64") || strings.ContainsAny(text, "\x1b\u202e") {
			t.Fatalf("missing %q or unsafe content: %q, next=%d", want, text, next)
		}
	}
}

func TestEventStreamPreviewLimits(t *testing.T) {
	first := usageBedrockChunk(strings.Repeat("☃", 90))
	second := usageBedrockChunk(`{"type":"ping"}`)
	wire := append(first, second...)
	for _, limit := range []int64{1, 92, 93, 94} {
		text, next := previewEventStream(bytes.NewReader(wire), 0, int64(len(wire)), limit)
		if int64(len(text)) > limit || !utf8.ValidString(text) || next != int64(len(first)) || (limit > 1 && !strings.Contains(text, "preview output truncated")) {
			t.Fatalf("limit %d: invalid page %q next=%d", limit, text, next)
		}
	}
	for _, tc := range []struct {
		name  string
		frame []byte
		count int
	}{
		{"frame count", second, 256},
		{"read budget", usageBedrockChunk(strings.Repeat("x", 450000)), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := bytes.Repeat(tc.frame, tc.count+1)
			total := int64(len(wire))
			r := bytes.NewReader(wire)
			text, next := previewEventStream(r, 0, total, debugPreviewLimit)
			if next != int64(len(tc.frame)*tc.count) || len(text) > debugPreviewLimit || strings.Count(text, `event "chunk"`) != tc.count {
				t.Fatalf("preview failed to page at frame boundary: %d, bytes=%d", next, len(text))
			}
			if text, next = previewEventStream(r, next, total, debugPreviewLimit); next != total || strings.Count(text, `event "chunk"`) != 1 {
				t.Fatalf("failed to resume on last frame: %d, bytes=%d", next, len(text))
			}
		})
	}
}
