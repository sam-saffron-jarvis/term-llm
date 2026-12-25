package music

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestLyriaInteraction(t *testing.T) {
	var payload map[string]json.RawMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1beta/interactions" || r.Header.Get("x-goog-api-key") != "test-only" {
			t.Error("unexpected Lyria request method, path, or account")
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		// The MIME override and actual response must agree.
		fmt.Fprint(w, `{"status":"completed","steps":[
		  {"type":"user_input","content":[{"type":"text","text":"not metadata"}]},
		  {"type":"model_output","content":[{"type":"text","text":"[Verse]"}]},
		  {"type":"model_output","content":[{"type":"audio","data":"UklGRgAAAABXQVZF","mime_type":"audio/wav"},{"type":"text","text":"song structure"}]}
		]}`)
	}))
	defer server.Close()
	result, err := newGeminiProvider("test-only", server.URL+"/v1beta").Generate(context.Background(), Request{
		Model: lyria35, Format: "wav", Prompt: "Dream pop", LyricsPrompt: "[Verse]\nWe sing.", DurationSeconds: 90,
	})
	must.NoErr(t, err)
	for field, want := range map[string]string{
		"model": `"lyria-3.5"`, "store": `false`,
		"input":           `"Dream pop\n\nAim for a duration of 90 seconds.\n\nUse these lyrics:\n[Verse]\nWe sing."`,
		"response_format": `{"type":"audio","mime_type":"audio/wav"}`,
	} {
		if got := string(payload[field]); got != want {
			t.Errorf("%s = %s, want %s", field, got, want)
		}
	}
	if string(result.Data) != "RIFF\x00\x00\x00\x00WAVE" || result.Format != "wav" || result.MimeType != "audio/wav" || string(result.Metadata) != `{"text":["[Verse]","song structure"]}` {
		t.Errorf("unexpected result: %+v", result)
	}
}

func TestLyriaRequestRejectsUnsupportedOptions(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("unsupported request reached provider")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	p := newGeminiProvider("test-only", server.URL)
	for _, tt := range []struct {
		name string
		req  Request
		want string
	}{
		{"realtime", Request{Model: "lyria-realtime-exp"}, "WebSocket"},
		{"vertex", Request{Model: "lyria-002"}, "Vertex AI"},
		{"wildcard", Request{Model: "lyria*"}, "unsupported Gemini music model"},
		{"clip length", Request{DurationSeconds: 3}, "always generates 30 seconds"},
		{"clip format", Request{Format: "wav"}, "WAV requires lyria-3.5"},
		{"streaming", Request{Streaming: true}, "--streaming"},
		{"quote", Request{QuoteOnly: true}, "--quote"},
		{"instrumental with lyrics", Request{LyricsPrompt: "lyrics", ForceInstrumental: true}, "cannot be combined"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.req.Prompt = "music"
			_, err := p.Generate(context.Background(), tt.req)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v; want %q", err, tt.want)
			}
		})
	}
}

func TestDecodeLyriaInteractionErrors(t *testing.T) {
	for _, tt := range []struct{ name, body, want string }{
		{"failed", `{"status":"failed","errors":[{"message":"prompt not accepted"}]}`, "prompt not accepted"},
		{"no audio", `{"status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"lyrics"}]}]}`, "did not contain inline audio"},
		{"invalid audio", `{"steps":[{"type":"model_output","content":[{"type":"audio","data":"!","mime_type":"audio/mpeg"}]}]}`, "decode Lyria audio"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeLyriaInteraction([]byte(tt.body))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v; want %q", err, tt.want)
			}
		})
	}
}

func TestLyriaRejectsMismatchedAudioFormat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// If MIME is missing, the ID3 header identifies the MP3. Never label it WAV.
		fmt.Fprint(w, `{"status":"completed","steps":[{"type":"model_output","content":[{"type":"audio","data":"SUQz"}]}]}`)
	}))
	defer srv.Close()
	p := newGeminiProvider("test-only", srv.URL)
	result, err := p.Generate(context.Background(), Request{Model: lyria35, Format: "wav", Prompt: "music"})
	if result != nil || err == nil || !strings.Contains(err.Error(), "returned mp3 audio instead of requested wav") {
		t.Fatalf("result = %v, error = %v", result, err)
	}
}
