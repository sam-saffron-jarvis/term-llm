package usagetap

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

const (
	geminiRoot      = "https://generativelanguage.googleapis.com"
	geminiCreate    = geminiRoot + "/v1beta/interactions"
	interactionHead = `{"model":"lyria-3.5","status":"completed","steps":[{"type":"model_output","content":[`
	inlineAudio     = `{"type":"audio","data":"QUFB","mime_type":"audio/mpeg"}`
	interactionTail = `]}]}`
)

func interactionResponse(t testing.TB, method, endpoint string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, endpoint, nil)
	must.NoErr(t, err)
	return &http.Response{
		Request: req, StatusCode: http.StatusOK,
		Header: http.Header{"Content-Type": {"application/json; charset=utf-8"}},
	}
}

func newTestInteractionsTap(t testing.TB) Tap {
	t.Helper()
	tap, protocol := ForHTTPResponse(geminiRoot+"/v1beta", true, interactionResponse(t, "POST", geminiCreate))
	if protocol != GeminiInteractions {
		t.Fatalf("protocol = %q", protocol)
	}
	return tap
}

func feedChunks(tap Tap, data []byte, size int) {
	for len(data) > 0 {
		n := min(size, len(data))
		tap.Feed(data[:n])
		data = data[n:]
	}
}

func TestInteractionsLargeResponse(t *testing.T) {
	const large = 3 << 20
	noise := strings.Repeat("z", large)
	body := []byte(`{"unknown":"` + noise + `","steps":[` +
		`{"type":"user_input","content":[{"type":"audio","data":"ignored"}]},` +
		`{"content":[{"data":"` + strings.Repeat("A", large) + `\u0041\/\uD83D\uDE03é","mime_type":"audio/mpeg","t\u0079pe":"aud\u0069o"},` +
		`{"type":"text","text":"` + noise + `"},{"type":"image","data":"ignored"}],"type":"model_output"}],` +
		`"errors":[],"another":"` + noise + `","status":"completed","model":"lyria-3.5","service_tier":"standard",` +
		`"usage":{"total_input_tokens":0,"total_output_tokens":12,"total_cached_tokens":0,"total_thought_tokens":7,"total_tokens":19,"total_tool_use_tokens":5}}`)
	tap := newTestInteractionsTap(t)
	feedChunks(tap, body, 1019)
	if pre := DiagnosticSnapshot(tap, true); pre != nil {
		t.Fatalf("published before Finish: %+v", pre)
	}
	got := tap.Finish(true)
	want := Usage{Input: 0, Output: 12, Total: 19, CachedInput: 0, Reasoning: 7, CacheWrite: -1,
		Source: Reported, Model: "lyria-3.5", Tier: "standard", LyriaCompleted: true}
	if got != want || tap.Finish(false) != got {
		t.Fatalf("usage = %+v, want %+v", got, want)
	}
	meta := DiagnosticSnapshot(tap, true)
	wantSummary := InteractionMetadata{TextBlocks: 1, AudioBlocks: 1, InlineAudioBytes: large + 8, AudioMIMEType: "audio/mpeg"}
	if meta == nil || meta.Interaction == nil || *meta.Interaction != wantSummary || meta.State != "observed" || meta.Status != "completed" {
		t.Fatalf("metadata = %+v, want interactions %+v", meta, wantSummary)
	}
	meta.Interaction.AudioBlocks++
	if next := DiagnosticSnapshot(tap, true); *next.Interaction != wantSummary {
		t.Fatal("caller mutated tap diagnostics")
	}
}

func TestInteractionsCompletionEvidence(t *testing.T) {
	for _, tc := range []struct {
		name  string
		body  string
		valid bool
		audio int
	}{
		{"complete without usage", interactionHead + inlineAudio + interactionTail, true, 1},
		{"uri only", interactionHead + `{"type":"audio","uri":"https://example.org/audio"}` + interactionTail, false, 1},
		{"empty only", interactionHead + `{"type":"audio","data":""}` + interactionTail, false, 1},
		{"elided different field cannot attest inline", interactionHead + `{"type":"audio","other":"` + strings.Repeat("Q", interactionStringLimit) + `","data":""}` + interactionTail, false, 1},
		{"byte-split escapes", interactionHead + `{"t\u0079pe":"aud\u0069o","data":"\u0041\uD83D\uDE03é"}` + interactionTail, true, 1},
		{"mixed inline and uri", interactionHead + inlineAudio + `,{"type":"audio","uri":"https://example.org/audio"}` + interactionTail, false, 2},
		{"mixed inline and empty", interactionHead + inlineAudio + `,{"type":"audio","data":""}` + interactionTail, false, 2},
		{"multiple inline", interactionHead + inlineAudio + `,` + inlineAudio + interactionTail, false, 2},
		{"not model output", strings.Replace(interactionHead, "model_output", "user_input", 1) + inlineAudio + interactionTail, false, 0},
		{"agent thought ignored", strings.TrimSuffix(interactionHead+inlineAudio+interactionTail, "]}") + `,{"type":"thought","content":"not an output array"}]}`, true, 1},
		{"untrusted model lookalike", strings.Replace(interactionHead, "lyria-3.5", "models/lyria-3.5", 1) + inlineAudio + interactionTail, false, 1},
		{"other model", strings.Replace(interactionHead, "lyria-3.5", "gemini-flash", 1) + inlineAudio + interactionTail, false, 1},
		{"no served model", strings.Replace(interactionHead, `"model":"lyria-3.5",`, "", 1) + inlineAudio + interactionTail, false, 1},
		{"pending output", strings.Replace(interactionHead, "completed", "in_progress", 1) + inlineAudio + interactionTail, false, 1},
		{"failed with errors", strings.Replace(interactionHead, "completed", "failed", 1) + inlineAudio + `]}],"errors":[{"code":"private","message":"secret"}]}`, false, 1},
		{"nonstandard tier", interactionHead + inlineAudio + `]}],"service_tier":"priority"}`, false, 1},
		{"background", interactionHead + inlineAudio + `]}],"background":true}`, false, 1},
		{"stream", interactionHead + inlineAudio + `]}],"stream":true}`, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tap := newTestInteractionsTap(t)
			feedChunks(tap, []byte(tc.body), 1)
			if got := tap.Finish(true); got.LyriaCompleted != tc.valid || got.Source != Unknown || got.Input != -1 || got.Output != -1 {
				t.Fatalf("usage = %+v", got)
			}
			meta := DiagnosticSnapshot(tap, true)
			if meta == nil || meta.Interaction == nil || meta.State != "observed" || meta.Interaction.AudioBlocks != tc.audio {
				t.Fatalf("metadata = %+v", meta)
			}
			if tc.name == "failed with errors" {
				encoded, err := json.Marshal(meta)
				if err != nil || meta.Status != "failed" || meta.Interaction.ErrorCount != 1 || strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), "secret") {
					t.Fatalf("error diagnostics = %s (%v)", encoded, err)
				}
			}
		})
	}
}

func TestInteractionsIncompleteOrMalformed(t *testing.T) {
	valid := interactionHead + inlineAudio + interactionTail
	big := strings.Repeat("x", interactionStringLimit+5)
	for _, tc := range []struct {
		name       string
		body       string
		incomplete bool
	}{
		{"transport incomplete despite valid JSON", valid, true},
		{"early EOF", valid[:len(valid)-1], false},
		{"trailing garbage", valid + "garbage", false},
		{"trailing document", valid + "{}", false},
		{"invalid root", "[]", false},
		{"bad skipped literal", strings.TrimSuffix(valid, "}") + `,"unknown":tr ue}`, false},
		{"bad skipped number", strings.TrimSuffix(valid, "}") + `,"unknown":01}`, false},
		{"duplicate model", strings.TrimSuffix(valid, "}") + `,"m\u006fdel":"lyria-3.5"}`, false},
		{"duplicate steps", strings.TrimSuffix(valid, "}") + `,"steps":[]}`, false},
		{"duplicate unknown nested", strings.TrimSuffix(valid, "}") + `,"unknown":{"x":"` + big + `","x":2}}`, false},
		{"duplicate audio field", interactionHead + `{"type":"audio","data":"` + big + `","data":"QUFB"}` + interactionTail, false},
		{"duplicate usage counter", strings.TrimSuffix(valid, "}") + `,"usage":{"total_output_tokens":1,"total_output_tokens":2}}`, false},
		{"invalid explicit counter", strings.TrimSuffix(valid, "}") + `,"usage":{"total_input_tokens":-1}}`, false},
		{"invalid escaped surrogate in elision", interactionHead + `{"type":"audio","data":"` + big + `\uD800\u0041"}` + interactionTail, false},
		{"invalid UTF-8 in elision", interactionHead + `{"type":"audio","data":"` + big + "\xc0\x80" + `"}` + interactionTail, false},
		{"raw control byte in elision", interactionHead + `{"type":"audio","data":"` + big + "\n" + `"}` + interactionTail, false},
		{"invalid escape in elision", interactionHead + `{"type":"audio","data":"` + big + `\q"}` + interactionTail, false},
		{"elided model", strings.Replace(valid, "lyria-3.5", big, 1), false},
		{"elided key", strings.TrimSuffix(valid, "}") + `,"` + big + `" : false}`, false},
		{"depth budget", strings.TrimSuffix(valid, "}") + `,"unknown":` + strings.Repeat("[", interactionDepthLimit) + `0` + strings.Repeat("]", interactionDepthLimit) + `}`, false},
		{"block budget", interactionHead + inlineAudio + strings.Repeat(`,{"type":"text"}`, interactionBlockLimit) + interactionTail, false},
		{"metadata budget", strings.TrimSuffix(valid, "}") + `,"unknown":` + strings.Repeat("1", interactionJSONLimit) + `}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tap := newTestInteractionsTap(t)
			feedChunks(tap, []byte(tc.body), 1)
			if got := tap.Finish(!tc.incomplete); got != emptyUsage() {
				t.Fatalf("usage = %+v", got)
			}
			if meta := DiagnosticSnapshot(tap, true); meta == nil || meta.State != "partial" || meta.Interaction != nil || meta.Status != "" {
				t.Fatalf("metadata = %+v", meta)
			}
		})
	}
}

func TestInteractionsResponseSelectionAndTrust(t *testing.T) {
	for _, tc := range []struct {
		name, root, method, endpoint, host    string
		edit                                  func(resp *http.Response)
		adapters, selected, observed, trusted bool
	}{
		{name: "versioned root", root: geminiRoot + "/v1beta/", endpoint: geminiCreate, adapters: true, selected: true, observed: true, trusted: true},
		{name: "stable under bare root", root: geminiRoot, endpoint: geminiRoot + "/v1/interactions", adapters: true, selected: true, observed: true, trusted: true},
		{name: "normalized authority", root: "https://GENERATIVELANGUAGE.GOOGLEAPIS.COM:443", endpoint: geminiCreate, host: "GENERATIVELANGUAGE.GOOGLEAPIS.COM:443", adapters: true, selected: true, observed: true, trusted: true},
		{name: "unversioned is diagnostics only", root: geminiRoot, endpoint: geminiRoot + "/interactions", adapters: true, selected: true, observed: true},
		{name: "versioned after arbitrary configured prefix", root: "https://gateway.local/gemini", endpoint: "https://gateway.local/gemini/v1beta/interactions", adapters: true, selected: true, observed: true},
		{name: "exact route cannot mismatch root", root: geminiRoot + "/v1", endpoint: geminiCreate, adapters: true},
		{name: "retrieval", root: geminiRoot, endpoint: geminiCreate, method: "GET", adapters: true},
		{name: "nested URL", root: geminiRoot, endpoint: geminiCreate + "/id", adapters: true},
		{name: "unknown prefix", root: geminiRoot, endpoint: geminiRoot + "/prefix/v1beta/interactions", adapters: true},
		{name: "encoded route", root: geminiRoot, endpoint: geminiRoot + "/v1beta/inte%72actions", adapters: true},
		{name: "disabled", root: geminiRoot, endpoint: geminiCreate},
		{name: "effective host mismatch", root: geminiRoot, endpoint: geminiCreate, host: "evil.example", adapters: true, selected: true, observed: true},
		{name: "effective host port mismatch", root: geminiRoot, endpoint: geminiCreate, host: "generativelanguage.googleapis.com:8443", adapters: true, selected: true, observed: true},
		{name: "URL authority mismatch", root: geminiRoot, endpoint: "https://gateway.local/v1beta/interactions", host: "generativelanguage.googleapis.com", adapters: true, selected: true, observed: true},
		{name: "lookalike root", root: geminiRoot + ".test", endpoint: geminiCreate, adapters: true, selected: true, observed: true},
		{name: "unexpected origin scheme", root: geminiRoot, endpoint: strings.Replace(geminiCreate, "https", "http", 1), adapters: true, selected: true, observed: true},
		{name: "unexpected canonical-root path", root: geminiRoot + "/prefix", endpoint: geminiRoot + "/prefix/v1/interactions", adapters: true, selected: true, observed: true},
		{name: "query", root: geminiRoot, endpoint: geminiCreate + "?other=true", adapters: true, selected: true, observed: true},
		{name: "non-2xx", root: geminiRoot, endpoint: geminiCreate, adapters: true, selected: true, observed: true, edit: func(r *http.Response) { r.StatusCode = 400 }},
		{name: "invalid content type", root: geminiRoot, endpoint: geminiCreate, adapters: true, selected: true, edit: func(r *http.Response) { r.Header.Set("Content-Type", "application/json; garbage") }},
		{name: "duplicate content type", root: geminiRoot, endpoint: geminiCreate, adapters: true, selected: true, edit: func(r *http.Response) { r.Header.Add("Content-Type", "application/json") }},
		{name: "unsupported SSE", root: geminiRoot, endpoint: geminiCreate, adapters: true, selected: true, edit: func(r *http.Response) { r.Header.Set("Content-Type", "text/event-stream") }},
		{name: "compressed", root: geminiRoot, endpoint: geminiCreate, adapters: true, selected: true, edit: func(r *http.Response) { r.Header.Set("Content-Encoding", "gzip") }},
		{name: "identity", root: geminiRoot, endpoint: geminiCreate, adapters: true, selected: true, observed: true, trusted: true, edit: func(r *http.Response) { r.Header.Set("Content-Encoding", "Identity") }},
		{name: "decompressed", root: geminiRoot, endpoint: geminiCreate, adapters: true, selected: true, edit: func(r *http.Response) { r.Uncompressed = true }},
		{name: "missing request", root: geminiRoot, endpoint: geminiCreate, adapters: true, edit: func(r *http.Response) { r.Request = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method := tc.method
			if method == "" {
				method = "POST"
			}
			resp := interactionResponse(t, method, tc.endpoint)
			resp.Request.Host = tc.host
			if tc.edit != nil {
				tc.edit(resp)
			}
			tap, protocol := ForHTTPResponse(tc.root, tc.adapters, resp)
			tap.Feed([]byte(interactionHead + inlineAudio + interactionTail))
			u := tap.Finish(true)
			meta := DiagnosticSnapshot(tap, true)
			if (protocol == GeminiInteractions) != tc.selected || (meta != nil && meta.Status == "completed") != tc.observed || u.LyriaCompleted != tc.trusted {
				t.Fatalf("protocol = %q, metadata = %+v, usage = %+v", protocol, meta, u)
			}
		})
	}
}

func TestInteractionsUsageJSONCompatibility(t *testing.T) {
	tap := newTestInteractionsTap(t)
	tap.Feed([]byte(interactionHead + inlineAudio + `]}],"usage":{"total_output_tokens":0}}`))
	usage := tap.Finish(true)
	data, err := json.Marshal(ObservedUsage{Usage: usage, Protocol: GeminiInteractions})
	var decoded ObservedUsage
	if err != nil || json.Unmarshal(data, &decoded) != nil || decoded.Usage != usage || decoded.Protocol != GeminiInteractions ||
		!usage.LyriaCompleted || usage.Output != 0 || usage.Input != -1 {
		t.Fatalf("usage round trip: %s %+v (%v)", data, decoded, err)
	}
	// Decode old rows into a fresh snapshot, as the history reader does.
	var legacy ObservedUsage
	if err := json.Unmarshal([]byte(`{"protocol":"gemini","usage":{"source":"reported","input":10}}`), &legacy); err != nil || legacy.Usage.LyriaCompleted {
		t.Fatalf("old row unexpectedly attests completion: %+v (%v)", legacy, err)
	}
}

func BenchmarkInteractionsInlineAudio(b *testing.B) {
	for _, mib := range []int{1, 6, 30} {
		b.Run(fmt.Sprintf("%dMiB", mib), func(b *testing.B) {
			body := []byte(interactionHead + `{"type":"audio","data":"` + strings.Repeat("A", mib<<20) + `"}` + interactionTail)
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				tap := &interactionsTap{trusted: true}
				feedChunks(tap, body, 32<<10)
				if !tap.Finish(true).LyriaCompleted {
					b.Fatal("missing completion")
				}
			}
		})
	}
}
