package music

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func syntheticWAV(samples int) []byte {
	dataSize := samples * 2
	buf := make([]byte, 44+dataSize)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataSize))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], 1)
	binary.LittleEndian.PutUint32(buf[24:28], 44100)
	binary.LittleEndian.PutUint32(buf[28:32], 88200)
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataSize))
	for i := 0; i < samples; i++ {
		binary.LittleEndian.PutUint16(buf[44+i*2:46+i*2], uint16(1000))
	}
	return buf
}

func allowTestSignedURL(*url.URL) error { return nil }

func newTestChatGPTProvider(baseURL string, creds *credentials.ChatGPTCredentials, delegated bool) *ChatGPTProvider {
	p := newChatGPTProvider(baseURL, creds, delegated, nil)
	p.validateSignedURLFn = allowTestSignedURL
	return p
}

func TestChatGPTGenerateImmediateWithContinuationAndNoLeak(t *testing.T) {
	wavBytes := syntheticWAV(16)
	contBytes := []byte("encrypted-continuation-state-bytes")
	const signedWAVQuery = "sig=supersecretwavsig"
	const signedContQuery = "sig=supersecretcontsig"
	const accessToken = "oauth-secret-access-token"

	var gotMCP map[string]any
	var wavSawAuth, contSawAuth bool
	var mediaServer *httptest.Server
	mediaServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hasSecret := r.Header.Get("Authorization") != "" || r.Header.Get("ChatGPT-Account-ID") != "" || r.Header.Get("X-Gateway") != ""
		switch r.URL.Path {
		case "/clip.wav":
			wavSawAuth = hasSecret
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wavBytes)
		case "/clip.dat":
			contSawAuth = hasSecret
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(contBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mediaServer.Close()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/ps/mcp" {
			t.Errorf("unexpected MCP request %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer "+accessToken || r.Header.Get("ChatGPT-Account-ID") != "acct-1" || r.Header.Get("originator") != "term-llm" {
			t.Errorf("unexpected auth headers: %v", r.Header)
		}
		must.NoErr(t, json.NewDecoder(r.Body).Decode(&gotMCP))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result": map[string]any{
				"content": []map[string]any{
					{
						"type":     "resource_link",
						"name":     "sound-2.5s-0123456789ab.wav",
						"uri":      "sediment://file_wav",
						"mimeType": "audio/wav",
						"size":     len(wavBytes),
						"_meta":    map[string]any{"openai/downloadUrl": mediaServer.URL + "/clip.wav?" + signedWAVQuery},
					},
					{
						"type":     "resource_link",
						"name":     "sound-2.5s-0123456789ab.dat",
						"uri":      "sediment://file_dat",
						"mimeType": "application/octet-stream",
						"size":     len(contBytes),
						"_meta":    map[string]any{"openai/downloadUrl": mediaServer.URL + "/clip.dat?" + signedContQuery},
					},
				},
			},
		})
	}))
	defer apiServer.Close()

	logDir := t.TempDir()
	closeLog, err := runtimeoutput.Start(logDir)
	must.NoErr(t, err)

	p := newTestChatGPTProvider(apiServer.URL, &credentials.ChatGPTCredentials{
		AccessToken: accessToken,
		AccountID:   "acct-1",
		ExpiresAt:   time.Now().Add(time.Hour).Unix(),
	}, false)

	res, err := p.Generate(context.Background(), Request{
		Prompt:              "warm rhodes chord",
		Duration:            2.5,
		DurationSet:         true,
		Seed:                "42",
		Sections:            json.RawMessage(`[{"label":"intro","description":"soft keys","start":0,"end":1.2},{"description":"vinyl hiss","throughout":true}]`),
		IncludeContinuation: true,
		Debug:               true,
	})
	closeLog()
	must.NoErr(t, err)
	if !bytes.Equal(res.Data, wavBytes) || !bytes.Equal(res.ContinuationData, contBytes) || res.Format != "wav" || res.MimeType != "audio/wav" {
		t.Fatalf("unexpected result: format=%q mime=%q wav=%d cont=%d", res.Format, res.MimeType, len(res.Data), len(res.ContinuationData))
	}
	if wavSawAuth || contSawAuth {
		t.Fatal("signed asset downloads received OAuth or custom headers")
	}

	params := gotMCP["params"].(map[string]any)
	args := params["arguments"].(map[string]any)
	if params["name"] != "sound.generate_audio" || args["seconds"].(float64) != 2.5 || args["seed"].(float64) != 42 {
		t.Fatalf("unexpected MCP call: %#v", gotMCP)
	}
	debugRawBytes, err := os.ReadFile(filepath.Join(logDir, "tui.log"))
	must.NoErr(t, err)
	debugText := string(debugRawBytes)
	for _, secret := range []string{signedWAVQuery, signedContQuery, accessToken, "encrypted-continuation-state-bytes"} {
		if strings.Contains(debugText, secret) {
			t.Fatalf("debug log leaked sensitive value %q:\n%s", secret, debugText)
		}
	}
}

func TestChatGPTPendingPollSSEAndNoDuplicateSubmission(t *testing.T) {
	wavBytes := syntheticWAV(8)
	const taskID = "ag_0123456789abcdef0123456789abcdef"
	var generateCalls, pollCalls atomic.Int32

	mediaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(wavBytes)
	}))
	defer mediaServer.Close()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var env struct {
			ID     int `json:"id"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		must.NoErr(t, json.NewDecoder(r.Body).Decode(&env))
		switch env.Params.Name {
		case "sound.generate_audio":
			generateCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"Task %s is pending.\"}],\"structuredContent\":{\"status\":\"pending\",\"task_id\":%q}}}\n\n", env.ID, taskID, taskID)
		case "sound.get_audio_result":
			n := pollCalls.Add(1)
			if env.Params.Arguments["task_id"] != taskID {
				t.Errorf("poll task_id = %v, want %s", env.Params.Arguments["task_id"], taskID)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"Still pending\"}],\"structuredContent\":{\"status\":\"pending\"}}}\n\n", env.ID)
				return
			}
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":{\"content\":[{\"type\":\"resource_link\",\"name\":\"sound-3s-abcdef012345.wav\",\"mimeType\":\"audio/wav\",\"_meta\":{\"openai/downloadUrl\":%q}}]}}\n\n", env.ID, mediaServer.URL+"/out.wav")
		default:
			t.Errorf("unexpected tool %q", env.Params.Name)
		}
	}))
	defer apiServer.Close()

	p := newTestChatGPTProvider(apiServer.URL, &credentials.ChatGPTCredentials{
		AccessToken: "tok",
		ExpiresAt:   time.Now().Add(time.Hour).Unix(),
	}, false)
	res, err := p.Generate(context.Background(), Request{
		Prompt:       "bell chime",
		Duration:     3,
		DurationSet:  true,
		PollInterval: 5 * time.Millisecond,
		PollTimeout:  2 * time.Second,
	})
	must.NoErr(t, err)
	if !bytes.Equal(res.Data, wavBytes) {
		t.Fatalf("unexpected wav bytes")
	}
	if generateCalls.Load() != 1 || pollCalls.Load() != 2 {
		t.Fatalf("generate=%d poll=%d, want 1 and 2", generateCalls.Load(), pollCalls.Load())
	}
}

func TestChatGPTCancelDuringPollStopsCleanly(t *testing.T) {
	var generateCalls atomic.Int32
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		generateCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"pending ag_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}]}}`)
	}))
	defer apiServer.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(25 * time.Millisecond)
		cancel()
	}()
	p := newTestChatGPTProvider(apiServer.URL, &credentials.ChatGPTCredentials{
		AccessToken: "tok",
		ExpiresAt:   time.Now().Add(time.Hour).Unix(),
	}, false)
	_, err := p.Generate(ctx, Request{
		Prompt:       "rain",
		Duration:     5,
		DurationSet:  true,
		PollInterval: 5 * time.Second,
		PollTimeout:  30 * time.Second,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if generateCalls.Load() != 1 {
		t.Fatalf("generateCalls = %d, want 1", generateCalls.Load())
	}
}

func TestChatGPTErrorsDoNotResubmitOrLeakTaskOrLinks(t *testing.T) {
	const taskID = "ag_deadbeefdeadbeefdeadbeefdeadbeef"
	const signedLink = "https://sdmnt.oaiusercontent.com/clip.wav?sig=leakcheck999"

	for _, tc := range []struct {
		name       string
		status     int
		retryAfter string
		body       string
		wantSubstr string
	}{
		{"moderation_blocked", 200, "", fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"blocked %s %s"}],"structuredContent":{"status":"moderation_blocked","task_id":%q}}}`, taskID, signedLink, taskID), "Sound blocked this clip"},
		{"unconfirmed", 200, "", fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"unconfirmed %s"}],"structuredContent":{"status":"unconfirmed","task_id":%q}}}`, taskID, taskID), "unconfirmed"},
		{"resource_exhausted", 200, "", `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"resource_exhausted ` + taskID + `"}]}}`, "usage limit"},
		{"http_429", 429, "15", `{"error":"rate limit ` + taskID + `"}`, "Retry in 15s"},
		{"http_500", 500, "", `internal error ` + signedLink, "HTTP 500"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			p := newTestChatGPTProvider(srv.URL, &credentials.ChatGPTCredentials{
				AccessToken: "secret-token",
				ExpiresAt:   time.Now().Add(time.Hour).Unix(),
			}, false)
			_, err := p.Generate(context.Background(), Request{Prompt: "test", Duration: 2, DurationSet: true})
			if err == nil {
				t.Fatal("expected error")
			}
			if calls.Load() != 1 {
				t.Fatalf("calls = %d, want 1 (no duplicate submissions)", calls.Load())
			}
			msg := err.Error()
			if !strings.Contains(strings.ToLower(msg), strings.ToLower(tc.wantSubstr)) {
				t.Fatalf("err = %q, want substring %q", msg, tc.wantSubstr)
			}
			for _, forbidden := range []string{taskID, "leakcheck999", "secret-token"} {
				if strings.Contains(msg, forbidden) {
					t.Fatalf("error leaked %q: %s", forbidden, msg)
				}
			}
		})
	}
}

func TestChatGPTDirectExtendUploadsViaFilesProtocol(t *testing.T) {
	wavBytes := syntheticWAV(12)
	datBytes := []byte("private-encrypted-latents-v1")
	datPath := filepath.Join(t.TempDir(), "take1.dat")
	must.NoErr(t, os.WriteFile(datPath, datBytes, 0o600))

	var steps []string
	var finalizeCalls atomic.Int32
	var blobSawAuth bool
	var blobTypeHeader string
	var gotExtendArgs map[string]any

	var blobServer *httptest.Server
	blobServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/upload-blob":
			steps = append(steps, "blob-put")
			blobSawAuth = r.Header.Get("Authorization") != "" || r.Header.Get("ChatGPT-Account-ID") != ""
			blobTypeHeader = r.Header.Get("x-ms-blob-type")
			body, _ := io.ReadAll(r.Body)
			if !bytes.Equal(body, datBytes) {
				t.Errorf("uploaded bytes mismatch: got %q", body)
			}
			w.WriteHeader(http.StatusCreated)
		case "/extended.wav":
			steps = append(steps, "wav-get")
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wavBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer blobServer.Close()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/files":
			steps = append(steps, "files-create")
			var body map[string]any
			must.NoErr(t, json.NewDecoder(r.Body).Decode(&body))
			if body["file_name"] != "take1.dat" || int(body["file_size"].(float64)) != len(datBytes) || body["use_case"] != "codex" {
				t.Errorf("unexpected /files payload: %#v", body)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"file_id":    "file_abc123",
				"upload_url": blobServer.URL + "/upload-blob?sig=secretupload",
			})
		case "/files/file_abc123/uploaded":
			steps = append(steps, "files-finalize")
			if finalizeCalls.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "retry"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":       "success",
				"download_url": "https://sdmnt.oaiusercontent.com/uploaded/file_abc123?sig=secretref",
			})
		case "/ps/mcp":
			steps = append(steps, "mcp-extend")
			var env struct {
				ID     int `json:"id"`
				Params struct {
					Name      string         `json:"name"`
					Arguments map[string]any `json:"arguments"`
				} `json:"params"`
			}
			must.NoErr(t, json.NewDecoder(r.Body).Decode(&env))
			if env.Params.Name != "sound.extend_audio" {
				t.Errorf("tool = %q, want sound.extend_audio", env.Params.Name)
			}
			gotExtendArgs = env.Params.Arguments
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      env.ID,
				"result": map[string]any{
					"content": []map[string]any{{
						"type":     "resource_link",
						"name":     "sound-4s-abcdef123456.wav",
						"mimeType": "audio/wav",
						"_meta":    map[string]any{"openai/downloadUrl": blobServer.URL + "/extended.wav"},
					}},
				},
			})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiServer.Close()

	p := newTestChatGPTProvider(apiServer.URL, &credentials.ChatGPTCredentials{
		AccessToken: "tok",
		AccountID:   "acct",
		ExpiresAt:   time.Now().Add(time.Hour).Unix(),
	}, false)
	res, err := p.Generate(context.Background(), Request{
		Prompt:      "resolve softly",
		Duration:    4,
		DurationSet: true,
		ExtendPath:  datPath,
	})
	must.NoErr(t, err)
	if !bytes.Equal(res.Data, wavBytes) {
		t.Fatal("unexpected extended wav")
	}
	if blobSawAuth || blobTypeHeader != "BlockBlob" {
		t.Fatalf("blobSawAuth=%v blobType=%q", blobSawAuth, blobTypeHeader)
	}
	src := gotExtendArgs["source_state"].(map[string]any)
	if src["file_id"] != "file_abc123" || src["download_url"] != "https://sdmnt.oaiusercontent.com/uploaded/file_abc123?sig=secretref" {
		t.Fatalf("unexpected source_state: %#v", src)
	}
	wantSteps := "files-create,blob-put,files-finalize,files-finalize,mcp-extend,wav-get"
	if got := strings.Join(steps, ","); got != wantSteps {
		t.Fatalf("steps = %s, want %s", got, wantSteps)
	}
}

func TestChatGPTDelegatedProxyRoutingFailsClosedAndRejectsExtend(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/backend/ps/mcp" {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer delegated-token-0123456789" {
			t.Errorf("missing delegated bearer token: %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"reached backend"}]}}`)
	}))
	defer srv.Close()

	// Register granted pair: codex root -> chatgpt-backend companion.
	must.NoErr(t, proxyclient.Register([]proxyclient.Binding{
		{
			Root:         srv.URL + "/codex-granted",
			Kind:         "chatgpt",
			Token:        "delegated-token-0123456789",
			RelatedRoots: map[string]string{"chatgpt-backend": srv.URL + "/backend"},
		},
		{
			Root:  srv.URL + "/backend",
			Kind:  "chatgpt",
			Token: "delegated-token-0123456789",
		},
		{
			Root:  srv.URL + "/codex-no-companion",
			Kind:  "chatgpt",
			Token: "delegated-token-0123456789",
		},
	}))

	// 1. Missing chatgpt-backend grant must fail closed with no direct fallback.
	cfgMissing := &config.Config{Providers: map[string]config.ProviderConfig{
		"chatgpt": {BaseURL: srv.URL + "/codex-no-companion", ProxyBinding: srv.URL + "/codex-no-companion"},
	}}
	if _, err := NewConfiguredChatGPTProvider(cfgMissing, "chatgpt"); err == nil || !strings.Contains(err.Error(), "chatgpt-backend") {
		t.Fatalf("expected fail-closed chatgpt-backend error, got %v", err)
	}

	// 2. Granted chatgpt-backend routes to /backend/ps/mcp and rejects --extend before any call.
	cfgGranted := &config.Config{Providers: map[string]config.ProviderConfig{
		"chatgpt": {BaseURL: srv.URL + "/codex-granted", ProxyBinding: srv.URL + "/codex-granted"},
	}}
	p, err := NewConfiguredChatGPTProvider(cfgGranted, "chatgpt")
	must.NoErr(t, err)
	if !p.delegated || p.baseURL != srv.URL+"/backend" {
		t.Fatalf("delegated=%v baseURL=%q", p.delegated, p.baseURL)
	}

	datPath := filepath.Join(t.TempDir(), "clip.dat")
	must.NoErr(t, os.WriteFile(datPath, []byte("dat"), 0o600))
	if _, err := p.Generate(context.Background(), Request{Prompt: "more", Duration: 5, DurationSet: true, ExtendPath: datPath}); err == nil || !strings.Contains(err.Error(), "direct ChatGPT login") {
		t.Fatalf("expected delegated --extend refusal, got %v", err)
	}

	// Regular generate reaches /backend/ps/mcp with delegated token.
	_, err = p.Generate(context.Background(), Request{Prompt: "ping", Duration: 1, DurationSet: true})
	if err == nil || !strings.Contains(err.Error(), "ChatGPT Sound rejected") {
		t.Fatalf("expected backend response error, got %v", err)
	}
}

func TestChatGPTSignedDownloadSecurity(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"https://sdmnteastus.oaiusercontent.com/files/a.wav?sig=x", true},
		{"https://acct.blob.core.windows.net/c/b.wav?sv=1", true},
		{"https://chatgpt.com/asset.wav", true},
		{"https://api.openai.com/asset.wav", true},
		{"http://sdmnteastus.oaiusercontent.com/files/a.wav", false},
		{"https://sdmnteastus.oaiusercontent.com:8443/files/a.wav", false},
		{"https://user:pass@sdmnteastus.oaiusercontent.com/files/a.wav", false},
		{"https://oaiusercontent.com.evil.test/a.wav", false},
		{"https://127.0.0.1/a.wav", false},
	} {
		u, err := url.Parse(tc.raw)
		must.NoErr(t, err)
		got := validateSoundSignedURL(u) == nil
		if got != tc.want {
			t.Errorf("validateSoundSignedURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}

	// Refuses redirects and does not leak signed query params in error.
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example/steal", http.StatusFound)
	}))
	defer redir.Close()
	p := newTestChatGPTProvider("https://example.invalid", &credentials.ChatGPTCredentials{AccessToken: "t"}, false)
	_, err := p.downloadSignedAsset(context.Background(), &soundResourceLink{URL: redir.URL + "/a.wav?sig=secret_query_val"}, chatGPTSoundMaxWAVBytes, "WAV", false)
	if err == nil || !strings.Contains(err.Error(), "redirect") || strings.Contains(err.Error(), "secret_query_val") {
		t.Fatalf("unexpected redirect error: %v", err)
	}
}

func TestChatGPTValidation(t *testing.T) {
	p := newTestChatGPTProvider("https://example.invalid", &credentials.ChatGPTCredentials{AccessToken: "t"}, false)
	wavPath := filepath.Join(t.TempDir(), "not-a-dat.wav")
	must.NoErr(t, os.WriteFile(wavPath, syntheticWAV(4), 0o600))

	for _, tc := range []struct {
		name string
		req  Request
		want string
	}{
		{"empty prompt", Request{}, "prompt is required"},
		{"explicit zero duration", Request{Prompt: "p", Duration: 0, DurationSet: true}, "0.1 and 180"},
		{"non-tenths duration", Request{Prompt: "p", Duration: 1.25, DurationSet: true}, "0.1s increments"},
		{"over max duration", Request{Prompt: "p", Duration: 180.1, DurationSet: true}, "0.1 and 180"},
		{"bad format", Request{Prompt: "p", Format: "mp3"}, "only outputs wav"},
		{"model rejected", Request{Prompt: "p", Model: "sound"}, "fixed Sound connector"},
		{"seed out of range", Request{Prompt: "p", Seed: "9007199254740992"}, "--seed"},
		{"overlapping sections", Request{Prompt: "p", Duration: 10, DurationSet: true, Sections: json.RawMessage(`[{"description":"a","start":0,"end":5},{"description":"b","start":4,"end":8}]`)}, "overlaps"},
		{"section past duration", Request{Prompt: "p", Duration: 5, DurationSet: true, Sections: json.RawMessage(`[{"description":"a","start":0,"end":6}]`)}, "start < end <= duration"},
		{"throughout with start", Request{Prompt: "p", Duration: 5, DurationSet: true, Sections: json.RawMessage(`[{"description":"a","throughout":true,"start":0}]`)}, "throughout"},
		{"extend wav rejected", Request{Prompt: "p", ExtendPath: wavPath}, "paired .dat"},
		{"quote rejected", Request{Prompt: "p", QuoteOnly: true}, "--quote"},
		{"streaming rejected", Request{Prompt: "p", Streaming: true}, "--streaming"},
		{"lyrics rejected", Request{Prompt: "p", LyricsPrompt: "la la"}, "--lyrics"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := p.prepareRequest(tc.req); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestChatGPTUnauthorizedRefreshDirectAndDelegated(t *testing.T) {
	wavBytes := syntheticWAV(8)
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(wavBytes)
	}))
	defer media.Close()

	// Direct 401 refresh retries once.
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") != "Bearer refreshed-tok" {
			t.Errorf("expected refreshed token, got %q", r.Header.Get("Authorization"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": 1,
			"result": map[string]any{"content": []map[string]any{{
				"type": "resource_link", "name": "sound-1s-000000000000.wav", "mimeType": "audio/wav",
				"_meta": map[string]any{"openai/downloadUrl": media.URL + "/ok.wav"},
			}}},
		})
	}))
	defer api.Close()

	origRefresh := refreshRejectedChatGPTMusicCreds
	t.Cleanup(func() { refreshRejectedChatGPTMusicCreds = origRefresh })
	refreshRejectedChatGPTMusicCreds = func(creds *credentials.ChatGPTCredentials, rejected string) error {
		creds.AccessToken = "refreshed-tok"
		return nil
	}

	p := newTestChatGPTProvider(api.URL, &credentials.ChatGPTCredentials{
		AccessToken: "stale-tok",
		ExpiresAt:   time.Now().Add(time.Hour).Unix(),
	}, false)
	res, err := p.Generate(context.Background(), Request{Prompt: "ping", Duration: 1, DurationSet: true})
	must.NoErr(t, err)
	if calls.Load() != 2 || !bytes.Equal(res.Data, wavBytes) {
		t.Fatalf("calls=%d len=%d", calls.Load(), len(res.Data))
	}

	// Delegated 401 with login-required stops without retrying.
	var delCalls atomic.Int32
	delAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		delCalls.Add(1)
		w.Header().Set("X-Term-LLM-Proxy-Upstream-Auth", "login-required")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer delAPI.Close()
	dp := newTestChatGPTProvider(delAPI.URL, &credentials.ChatGPTCredentials{AccessToken: "proxy-tok", ExpiresAt: 4102444800}, true)
	if _, err := dp.Generate(context.Background(), Request{Prompt: "ping", Duration: 1, DurationSet: true}); err == nil || !strings.Contains(err.Error(), "re-authentication") || delCalls.Load() != 1 {
		t.Fatalf("err=%v calls=%d", err, delCalls.Load())
	}
}

func TestChatGPTPollRetriesTransientErrorsAndBoundsUnknowns(t *testing.T) {
	wavBytes := syntheticWAV(8)
	const taskID = "ag_11111111111111111111111111111111"
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(wavBytes)
	}))
	defer media.Close()

	// Poll recovers from 503 and 429 while never replaying sound.generate_audio.
	var genCalls, pollCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var env struct {
			ID     int `json:"id"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		must.NoErr(t, json.NewDecoder(r.Body).Decode(&env))
		if env.Params.Name == "sound.generate_audio" {
			genCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": env.ID,
				"result": map[string]any{
					// Incidental "failed" in text must NOT override structured pending status.
					"content":           []map[string]any{{"type": "text", "text": "Prompt: dramatic failed mission cue"}},
					"structuredContent": map[string]any{"status": "pending", "task_id": taskID},
				},
			})
			return
		}
		switch pollCalls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": env.ID,
				"result": map[string]any{
					"structuredContent": map[string]any{"status": "completed"},
					"content": []map[string]any{{
						"type": "resource_link", "name": "sound-1s-000000000000.wav", "mimeType": "audio/wav",
						"_meta": map[string]any{"openai/downloadUrl": media.URL + "/ok.wav"},
					}},
				},
			})
		}
	}))
	defer api.Close()

	p := newTestChatGPTProvider(api.URL, &credentials.ChatGPTCredentials{AccessToken: "tok", ExpiresAt: time.Now().Add(time.Hour).Unix()}, false)
	res, err := p.Generate(context.Background(), Request{Prompt: "cue", Duration: 1, DurationSet: true, PollInterval: 5 * time.Millisecond, PollTimeout: 2 * time.Second})
	must.NoErr(t, err)
	if !bytes.Equal(res.Data, wavBytes) || genCalls.Load() != 1 || pollCalls.Load() != 3 {
		t.Fatalf("gen=%d poll=%d len=%d", genCalls.Load(), pollCalls.Load(), len(res.Data))
	}

	// Consecutive unknowns after pending stop after one follow-up.
	var unkGen, unkPoll atomic.Int32
	unkAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var env struct {
			ID     int `json:"id"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		must.NoErr(t, json.NewDecoder(r.Body).Decode(&env))
		status := "unknown"
		if env.Params.Name == "sound.generate_audio" {
			unkGen.Add(1)
			status = "pending"
		} else {
			unkPoll.Add(1)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": env.ID,
			"result": map[string]any{"structuredContent": map[string]any{"status": status, "task_id": taskID}},
		})
	}))
	defer unkAPI.Close()

	up := newTestChatGPTProvider(unkAPI.URL, &credentials.ChatGPTCredentials{AccessToken: "tok", ExpiresAt: time.Now().Add(time.Hour).Unix()}, false)
	if _, err := up.Generate(context.Background(), Request{Prompt: "cue", Duration: 1, DurationSet: true, PollInterval: 5 * time.Millisecond, PollTimeout: 2 * time.Second}); err == nil || !strings.Contains(err.Error(), "could not confirm") || unkGen.Load() != 1 || unkPoll.Load() != 2 {
		t.Fatalf("err=%v gen=%d poll=%d", err, unkGen.Load(), unkPoll.Load())
	}
}

func TestChatGPTStatusPrecedenceSSEEarlyFinishContinuationWarningAndProxyHints(t *testing.T) {
	wavBytes := syntheticWAV(8)
	// 1. Blocked/failed/isError status must fail even alongside a WAV link.
	for _, tc := range []struct {
		name  string
		reply soundMCPResponse
		want  string
	}{
		{
			name: "isError with wav link",
			reply: soundMCPResponse{Result: &soundMCPResult{
				IsError: true,
				Content: []soundMCPItem{
					{Type: "text", Text: "moderation_blocked"},
					{Type: "resource_link", Name: "a.wav", MimeType: "audio/wav", Meta: map[string]any{"openai/downloadUrl": "https://sdmnt.oaiusercontent.com/a.wav"}},
				},
			}},
			want: "Sound blocked this clip",
		},
		{
			name: "failed structured status with wav link",
			reply: soundMCPResponse{Result: &soundMCPResult{
				StructuredContent: map[string]any{"status": "failed"},
				Content:           []soundMCPItem{{Type: "resource_link", Name: "a.wav", MimeType: "audio/wav", Meta: map[string]any{"openai/downloadUrl": "https://sdmnt.oaiusercontent.com/a.wav"}}},
			}},
			want: "generation failed",
		},
		{
			name: "blocked structured status with wav link",
			reply: soundMCPResponse{Result: &soundMCPResult{
				StructuredContent: map[string]any{"status": "blocked"},
				Content:           []soundMCPItem{{Type: "resource_link", Name: "a.wav", MimeType: "audio/wav", Meta: map[string]any{"openai/downloadUrl": "https://sdmnt.oaiusercontent.com/a.wav"}}},
			}},
			want: "Sound blocked this clip",
		},
		{
			name: "rejected structured status with wav link",
			reply: soundMCPResponse{Result: &soundMCPResult{
				StructuredContent: map[string]any{"status": "rejected"},
				Content:           []soundMCPItem{{Type: "resource_link", Name: "a.wav", MimeType: "audio/wav", Meta: map[string]any{"openai/downloadUrl": "https://sdmnt.oaiusercontent.com/a.wav"}}},
			}},
			want: "rejected the request",
		},
		{
			name: "denied structured status with wav link",
			reply: soundMCPResponse{Result: &soundMCPResult{
				StructuredContent: map[string]any{"status": "denied"},
				Content:           []soundMCPItem{{Type: "resource_link", Name: "a.wav", MimeType: "audio/wav", Meta: map[string]any{"openai/downloadUrl": "https://sdmnt.oaiusercontent.com/a.wav"}}},
			}},
			want: "rejected the request",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := inspectSoundMCPReply(&tc.reply)
			if out.wav != nil || out.terminalErr == nil || !strings.Contains(out.terminalErr.Error(), tc.want) {
				t.Fatalf("out=%+v want %q", out, tc.want)
			}
		})
	}

	// 1b. Known unfinished statuses suppress links and retain task_id for polling.
	for _, status := range []string{"pending", "in_progress", "queued", "processing", "running", "unknown"} {
		t.Run("unfinished_"+status, func(t *testing.T) {
			out := inspectSoundMCPReply(&soundMCPResponse{Result: &soundMCPResult{
				StructuredContent: map[string]any{"status": status, "task_id": "ag_22222222222222222222222222222222"},
				Content: []soundMCPItem{
					{Type: "text", Text: "prompt with failed word"},
					{Type: "resource_link", Name: "a.wav", MimeType: "audio/wav", Meta: map[string]any{"openai/downloadUrl": "https://sdmnt.oaiusercontent.com/a.wav"}},
				},
			}})
			if out.wav != nil || out.continuation != nil || out.terminalErr != nil || out.taskID != "ag_22222222222222222222222222222222" || out.unknownStatus != (status == "unknown") {
				t.Fatalf("status=%q unexpected outcome: %+v", status, out)
			}
		})
	}

	// 1c. Completion wording (success/ready/complete/other non-unfinished) accepts returned WAV.
	for _, status := range []string{"success", "ready", "complete", "finished"} {
		t.Run("completed_"+status, func(t *testing.T) {
			out := inspectSoundMCPReply(&soundMCPResponse{Result: &soundMCPResult{
				StructuredContent: map[string]any{"status": status},
				Content: []soundMCPItem{
					{Type: "resource_link", Name: "a.wav", MimeType: "audio/wav", Meta: map[string]any{"openai/downloadUrl": "https://sdmnt.oaiusercontent.com/a.wav"}},
				},
			}})
			if out.terminalErr != nil || out.wav == nil || out.wav.URL != "https://sdmnt.oaiusercontent.com/a.wav" {
				t.Fatalf("status=%q unexpected outcome: %+v", status, out)
			}
		})
	}

	// 2. SSE finishes immediately on matching id even if server holds stream open,
	//    and failed continuation download preserves valid WAV with sanitized warning.
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/good.wav" {
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wavBytes)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer media.Close()

	streamReleased := make(chan struct{})
	sseAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"content\":[{\"type\":\"resource_link\",\"name\":\"a.wav\",\"mimeType\":\"audio/wav\",\"_meta\":{\"openai/downloadUrl\":%q}},{\"type\":\"resource_link\",\"name\":\"a.dat\",\"mimeType\":\"application/octet-stream\",\"_meta\":{\"openai/downloadUrl\":%q}}]}}\n\n", media.URL+"/good.wav", media.URL+"/bad.dat?sig=secret_cont_sig")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-streamReleased:
		}
	}))
	defer func() { close(streamReleased); sseAPI.Close() }()

	p := newTestChatGPTProvider(sseAPI.URL, &credentials.ChatGPTCredentials{AccessToken: "tok", ExpiresAt: time.Now().Add(time.Hour).Unix()}, false)
	res, err := p.Generate(context.Background(), Request{Prompt: "ping", Duration: 1, DurationSet: true, IncludeContinuation: true})
	must.NoErr(t, err)
	if !bytes.Equal(res.Data, wavBytes) || len(res.ContinuationData) != 0 || res.ContinuationWarning == "" || strings.Contains(res.ContinuationWarning, "secret_cont_sig") {
		t.Fatalf("unexpected continuation-warning result: wav=%d cont=%d warn=%q", len(res.Data), len(res.ContinuationData), res.ContinuationWarning)
	}

	// 3. Delegated failures identify the endpoint without assuming an outdated proxy.
	for _, code := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusBadGateway} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		dp := newTestChatGPTProvider(srv.URL, &credentials.ChatGPTCredentials{AccessToken: "proxy-tok", ExpiresAt: 4102444800}, true)
		_, err := dp.Generate(context.Background(), Request{Prompt: "ping", Duration: 1, DurationSet: true})
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), "POST /ps/mcp") || strings.Contains(err.Error(), "update term-llm proxy") {
			t.Fatalf("status %d err = %v", code, err)
		}
	}
}
