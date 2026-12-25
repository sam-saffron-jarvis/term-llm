package responses

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func testResponsesSpeechWAV() []byte {
	return testResponsesToneWAV(440)
}

func testResponsesToneWAV(hz float64) []byte {
	const sampleRate = 24000
	const samples = sampleRate / 4
	dataLen := samples * 2
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+dataLen))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate*2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(dataLen))
	for i := 0; i < samples; i++ {
		s := int16(0.25 * math.Sin(2*math.Pi*hz*float64(i)/float64(sampleRate)) * 32767)
		_ = binary.Write(&buf, binary.LittleEndian, s)
	}
	return buf.Bytes()
}

type capturedHandoverWireRequest struct {
	raw                []byte
	Type               string               `json:"type,omitempty"`
	Store              *bool                `json:"store,omitempty"`
	PreviousResponseID string               `json:"previous_response_id,omitempty"`
	Input              []ResponsesInputItem `json:"input"`
}

func decodeCapturedHandoverWire(t *testing.T, raw []byte) capturedHandoverWireRequest {
	t.Helper()
	var req capturedHandoverWireRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Errorf("decoding handover request: %v", err)
	}
	req.raw = append([]byte(nil), raw...)
	return req
}

func (r capturedHandoverWireRequest) inputAudioURLs(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, item := range r.Input {
		parts, ok := item.Content.([]any)
		if !ok {
			continue
		}
		for _, entry := range parts {
			m, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			if m["type"] == "input_audio" {
				if url, ok := m["audio_url"].(string); ok {
					out = append(out, url)
				}
			}
		}
	}
	return out
}

func TestPrepareResponsesAudioHandoverOnlyCurrentTurnAndGracefulFallback(t *testing.T) {
	wav := testResponsesSpeechWAV()
	earlier := core.AttachVoiceHandover(core.UserText("first turn"), wav, 250, core.VoiceHandoverInstruction)
	current := core.AttachVoiceHandover(core.UserText("second turn"), wav, 250, core.VoiceHandoverInstruction)

	t.Run("audio-capable sends current ephemeral audio and strips earlier turn", func(t *testing.T) {
		req := ResponsesRequest{
			AudioInput: true,
			Messages:   []Message{earlier, core.AssistantText("ok"), current},
		}
		hadMedia, err := prepareResponsesAudio(context.Background(), &req)
		must.NoErr(t, err)
		if !hadMedia {
			t.Fatal("expected hadMedia = true")
		}
		if !req.ephemeralAudio {
			t.Fatal("expected req.ephemeralAudio = true")
		}
		if req.Store == nil || *req.Store {
			t.Fatalf("expected req.Store = false for ephemeral clip, got %v", req.Store)
		}
		if core.HasEphemeralAudio([]Message{req.Messages[0]}) {
			t.Fatal("earlier turn ephemeral audio was not stripped")
		}
		if !core.HasEphemeralAudio([]Message{req.Messages[2]}) {
			t.Fatal("current turn ephemeral audio was lost")
		}
	})

	t.Run("non-audio strips ephemeral handover silently without unsupported notice", func(t *testing.T) {
		req := ResponsesRequest{
			AudioInput: false,
			Messages:   []Message{current},
		}
		hadMedia, err := prepareResponsesAudio(context.Background(), &req)
		must.NoErr(t, err)
		if hadMedia {
			t.Fatal("expected hadMedia = false when only ephemeral audio was present")
		}
		if req.ephemeralAudio {
			t.Fatal("expected req.ephemeralAudio = false when stripped")
		}
		if req.Store != nil {
			t.Fatalf("expected req.Store untouched when stripped, got %v", *req.Store)
		}
		if len(req.Messages[0].Parts) != 1 || req.Messages[0].Parts[0].Text != "second turn" {
			t.Fatalf("unexpected fallback message parts: %+v", req.Messages[0].Parts)
		}
	})
}

func TestPrepareBudgetedAudioPreservesBatchedSteeringAndStripsHistorical(t *testing.T) {
	wavOld := testResponsesToneWAV(330)
	wavSteer1 := testResponsesToneWAV(440)
	wavSteer2 := testResponsesToneWAV(550)

	oldTurn := core.AttachVoiceHandover(core.UserText("initial spoken turn"), wavOld, 250, core.VoiceHandoverInstruction)
	steer1 := core.AttachVoiceHandover(core.UserText("first correction"), wavSteer1, 250, core.VoiceHandoverInstruction)
	steer2 := core.AttachVoiceHandover(core.UserText("second correction"), wavSteer2, 250, core.VoiceHandoverInstruction)
	typedSteer := core.UserText("typed follow-up correction")
	assistantCall := Message{
		Role: RoleAssistant,
		Parts: []Part{{
			Type:     PartToolCall,
			ToolCall: &ToolCall{ID: "call_1", Name: "check", Arguments: json.RawMessage(`{}`)},
		}},
	}
	toolResult := Message{
		Role: RoleTool,
		Parts: []Part{{
			Type:       PartToolResult,
			ToolResult: &core.ToolResult{ID: "call_1", Name: "check", Content: "done"},
		}},
	}

	cases := []struct {
		name              string
		messages          []Message
		wantEphemeralIdxs []int
		wantHadMedia      bool
		wantEphemeralFlag bool
	}{
		{
			name:              "voice plus voice batched steering after tool keeps both current clips and strips historical",
			messages:          []Message{oldTurn, assistantCall, toolResult, steer1, steer2},
			wantEphemeralIdxs: []int{3, 4},
			wantHadMedia:      true,
			wantEphemeralFlag: true,
		},
		{
			name:              "voice plus typed batched steering after tool keeps voice clip and strips historical",
			messages:          []Message{oldTurn, assistantCall, toolResult, steer1, typedSteer},
			wantEphemeralIdxs: []int{3},
			wantHadMedia:      true,
			wantEphemeralFlag: true,
		},
		{
			name:              "voice plus typed batched steering with trailing developer hint keeps voice clip",
			messages:          []Message{oldTurn, assistantCall, toolResult, steer1, typedSteer, core.RequestOnlyText(RoleDeveloper, "wrap up")},
			wantEphemeralIdxs: []int{3},
			wantHadMedia:      true,
			wantEphemeralFlag: true,
		},
		{
			name:              "consecutive initial voice messages before any assistant reply keep both clips",
			messages:          []Message{core.SystemText("sys"), steer1, steer2},
			wantEphemeralIdxs: []int{1, 2},
			wantHadMedia:      true,
			wantEphemeralFlag: true,
		},
		{
			name:              "tool result turn after voice turn strips historical clip and clears ephemeral state",
			messages:          []Message{oldTurn, assistantCall, toolResult},
			wantEphemeralIdxs: nil,
			wantHadMedia:      false,
			wantEphemeralFlag: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := ResponsesRequest{AudioInput: true, Messages: tc.messages}
			hadMedia, err := prepareResponsesAudio(context.Background(), &req)
			must.NoErr(t, err)
			if hadMedia != tc.wantHadMedia {
				t.Fatalf("hadMedia = %t, want %t", hadMedia, tc.wantHadMedia)
			}
			if req.ephemeralAudio != tc.wantEphemeralFlag {
				t.Fatalf("ephemeralAudio = %t, want %t", req.ephemeralAudio, tc.wantEphemeralFlag)
			}
			if tc.wantEphemeralFlag {
				if req.Store == nil || *req.Store {
					t.Fatalf("expected req.Store = false, got %v", req.Store)
				}
			} else if req.Store != nil {
				t.Fatalf("expected req.Store = nil, got %v", *req.Store)
			}

			wantSet := make(map[int]bool, len(tc.wantEphemeralIdxs))
			for _, idx := range tc.wantEphemeralIdxs {
				wantSet[idx] = true
			}
			for i, msg := range req.Messages {
				gotHas := core.HasEphemeralAudio([]Message{msg})
				if gotHas != wantSet[i] {
					t.Fatalf("message[%d] HasEphemeralAudio = %t, want %t", i, gotHas, wantSet[i])
				}
				if !wantSet[i] {
					for _, p := range msg.Parts {
						if p.Ephemeral {
							t.Fatalf("message[%d] retained ephemeral part %+v", i, p)
						}
					}
				}
			}
		})
	}

	t.Run("budget overflow in batched voice+voice keeps newest clip and degrades older silently", func(t *testing.T) {
		limit := int64(len(wavSteer2) + 10)
		req := ResponsesRequest{
			AudioInput: true,
			Messages:   []Message{oldTurn, assistantCall, toolResult, steer1, steer2},
		}
		hadMedia, err := prepareBudgetedAudio(context.Background(), &req, limit)
		must.NoErr(t, err)
		if !hadMedia || !req.ephemeralAudio {
			t.Fatalf("expected newest clip kept: hadMedia=%t ephemeralAudio=%t", hadMedia, req.ephemeralAudio)
		}
		if req.withoutAudioContinuation {
			t.Fatal("ephemeral budget fallback must not emit AudioUnavailableNotice")
		}
		if core.HasEphemeralAudio([]Message{req.Messages[0]}) || core.HasEphemeralAudio([]Message{req.Messages[3]}) {
			t.Fatal("expected historical and over-budget older batched clip stripped")
		}
		if !core.HasEphemeralAudio([]Message{req.Messages[4]}) {
			t.Fatal("expected newest batched clip preserved")
		}
	})

	t.Run("failing ephemeral clip does not skip explicit audio in same message", func(t *testing.T) {
		explicit := Part{
			Type: PartFile,
			FileData: &core.ToolFileData{
				MediaType: core.WAVMediaType,
				Base64:    base64.StdEncoding.EncodeToString(wavSteer1),
				Filename:  "explicit.wav",
			},
		}
		badEphemeral := Part{
			Type:      PartFile,
			Ephemeral: true,
			FileData: &core.ToolFileData{
				MediaType: core.WAVMediaType,
				Base64:    "!bad-base64",
				Filename:  "voice-handover.wav",
			},
		}
		msg := Message{
			Role:  RoleUser,
			Parts: []Part{{Type: PartText, Text: "listen"}, badEphemeral, explicit},
		}
		req := ResponsesRequest{AudioInput: true, Messages: []Message{msg}}
		hadMedia, err := prepareResponsesAudio(context.Background(), &req)
		must.NoErr(t, err)
		if !hadMedia || req.ephemeralAudio {
			t.Fatalf("hadMedia=%t ephemeralAudio=%t, want true/false", hadMedia, req.ephemeralAudio)
		}
		if core.HasEphemeralAudio(req.Messages) {
			t.Fatal("corrupt ephemeral part was not stripped")
		}
		if !core.HasNonEphemeralAudio(req.Messages) {
			t.Fatal("explicit audio part was skipped after ephemeral failure")
		}
	})
}

func TestResponsesEphemeralAudioWebSocketNoRetentionAndClosesSocket(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		disableServerState   bool
		webSocketServerState bool
	}{
		{name: "openai_websocket", disableServerState: false, webSocketServerState: false},
		{name: "chatgpt_websocket", disableServerState: true, webSocketServerState: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wav := testResponsesToneWAV(440)
			wantAudioURL := responsesAudioURL(base64.StdEncoding.EncodeToString(wav))

			var connections atomic.Int32
			var reqNum atomic.Int32
			requests := make(chan capturedHandoverWireRequest, 8)
			upgrader := websocket.Upgrader{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				connections.Add(1)
				defer conn.Close()
				for {
					_, raw, err := conn.ReadMessage()
					if err != nil {
						return
					}
					requests <- decodeCapturedHandoverWire(t, raw)
					n := reqNum.Add(1)
					if n == 2 {
						// Emit a tool call on the ephemeral-audio turn to verify the socket is NOT pinned for tool continuation.
						_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.output_item.done","output_index":0,"item":`+audioTestToolCall+`}`))
					}
					_ = conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_ws_%d"}}`, n)))
				}
			}))
			defer server.Close()

			client := &ResponsesClient{
				BaseURL:              server.URL,
				UseWebSocket:         true,
				DisableServerState:   tc.disableServerState,
				WebSocketServerState: tc.webSocketServerState,
			}
			defer client.ResetConversation()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			call := func(msgs []Message) capturedHandoverWireRequest {
				t.Helper()
				s, err := client.Stream(ctx, ResponsesRequest{
					Model:          "gpt-6.3-astra",
					SessionID:      "sess-ws",
					Stream:         true,
					AudioInput:     true,
					ForceWebSocket: true,
					Messages:       msgs,
				}, false)
				must.NoErr(t, err)
				defer s.Close()
				drainStreamToDone(t, s)
				select {
				case req := <-requests:
					return req
				case <-ctx.Done():
					t.Fatal("timed out waiting for WebSocket request")
					return capturedHandoverWireRequest{}
				}
			}

			// Turn 0: clean typed turn establishes WS state (resp_ws_1) on connection #1.
			r0 := call([]Message{core.UserText("hello")})
			if r0.PreviousResponseID != "" || client.LastResponseID != "resp_ws_1" {
				t.Fatalf("turn 0: prev=%q last=%q", r0.PreviousResponseID, client.LastResponseID)
			}

			// Turn 1: ephemeral voice handover sends store:false, omits previous_response_id,
			// clears LastResponseID, and closes the WebSocket even when a tool call was emitted.
			voiceMsg := core.AttachVoiceHandover(core.UserText("check the file"), wav, 250, core.VoiceHandoverInstruction)
			r1 := call([]Message{core.UserText("hello"), core.AssistantText("hi"), voiceMsg})
			if r1.Type != "response.create" || r1.Store == nil || *r1.Store {
				t.Fatalf("turn 1 WS wire JSON must be response.create with store=false, got %s", string(r1.raw))
			}
			if r1.PreviousResponseID != "" {
				t.Fatalf("turn 1 WS must omit previous_response_id, got %q", r1.PreviousResponseID)
			}
			if urls := r1.inputAudioURLs(t); len(urls) != 1 || urls[0] != wantAudioURL {
				t.Fatalf("turn 1 WS audio urls = %v, want [%q]", urls, wantAudioURL)
			}
			if client.LastResponseID != "" {
				t.Fatalf("after ephemeral WS turn LastResponseID = %q, want empty", client.LastResponseID)
			}
			client.wsMu.Lock()
			wsConnAfter, wsBaselineAfter, wsLastReqAfter := client.wsConn, client.wsContinuationBaseline, client.wsLastRequest
			client.wsMu.Unlock()
			if wsConnAfter != nil || wsBaselineAfter != nil || wsLastReqAfter != nil {
				t.Fatalf("ephemeral WS turn retained socket/state: conn=%v baseline=%v lastReq=%v", wsConnAfter != nil, wsBaselineAfter != nil, wsLastReqAfter != nil)
			}

			// Turn 1b: tool result turn (even if caller kept voiceMsg unstripped in Messages)
			// dials a fresh WebSocket, strips historical clip, omits previous_response_id, and re-establishes clean state.
			toolCallMsg := Message{
				Role: RoleAssistant,
				Parts: []Part{
					{Type: PartToolCall, ToolCall: &ToolCall{ID: "call_1", Name: "inspect_media", Arguments: json.RawMessage(`{}`)}},
					{Type: PartProviderReplay, ProviderReplay: &ProviderReplayItem{Raw: json.RawMessage(audioTestToolCall)}},
				},
			}
			toolResultMsg := Message{
				Role:  RoleTool,
				Parts: []Part{{Type: PartToolResult, ToolResult: &core.ToolResult{ID: "call_1", Name: "inspect_media", Content: "ok"}}},
			}
			turn1b := []Message{core.UserText("hello"), core.AssistantText("hi"), voiceMsg, toolCallMsg, toolResultMsg}
			r1b := call(turn1b)
			if connections.Load() != 2 {
				t.Fatalf("expected fresh WebSocket connection after ephemeral turn, got %d connections", connections.Load())
			}
			if r1b.PreviousResponseID != "" {
				t.Fatalf("turn 1b must omit previous_response_id, got %q", r1b.PreviousResponseID)
			}
			if bytes.Contains(r1b.raw, []byte(`"input_audio"`)) || bytes.Contains(r1b.raw, []byte(core.VoiceHandoverInstruction)) {
				t.Fatalf("turn 1b replayed ephemeral handover: %s", string(r1b.raw))
			}
			if client.LastResponseID != "resp_ws_3" {
				t.Fatalf("after clean turn 1b LastResponseID = %q, want resp_ws_3", client.LastResponseID)
			}

			// Turn 2: typed follow-up cleanly reuses connection #2 with previous_response_id = resp_ws_3.
			turn2 := append(core.StripEphemeralMessages(turn1b), core.AssistantText("all good"), core.UserText("next question"))
			r2 := call(turn2)
			if connections.Load() != 2 {
				t.Fatalf("expected turn 2 to reuse clean connection #2, got %d connections", connections.Load())
			}
			if r2.PreviousResponseID != "resp_ws_3" {
				t.Fatalf("turn 2 previous_response_id = %q, want resp_ws_3", r2.PreviousResponseID)
			}
		})
	}
}

func TestResponsesEphemeralAudioWebSocketFallbackToHTTPNoStoreOrRetention(t *testing.T) {
	withResponsesWebSocketBaseBackoff(t, time.Millisecond)

	wav := testResponsesToneWAV(440)
	wantAudioURL := responsesAudioURL(base64.StdEncoding.EncodeToString(wav))

	var httpCaptured []capturedHandoverWireRequest
	httpTurn := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			http.Error(w, "websocket unavailable", http.StatusServiceUnavailable)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		httpCaptured = append(httpCaptured, decodeCapturedHandoverWire(t, body))
		respID := fmt.Sprintf("resp_fb_%d", httpTurn)
		httpTurn++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":%q}}\n\n", respID)
	}))
	defer server.Close()

	client := &ResponsesClient{
		BaseURL:                server.URL,
		UseWebSocket:           true,
		DisableServerState:     false,
		LastResponseID:         "resp_prior_clean",
		responseStateSessionID: "sess-fb",
		HTTPClient:             server.Client(),
	}
	defer client.ResetConversation()

	// Turn 1: WS upgrade fails -> falls back to HTTP; must send store:false, omit
	// previous_response_id, and clear LastResponseID after completion.
	voiceMsg := core.AttachVoiceHandover(core.UserText("dictated fallback"), wav, 250, core.VoiceHandoverInstruction)
	s1, err := client.Stream(context.Background(), ResponsesRequest{
		Model:      "gpt-6.3-astra",
		SessionID:  "sess-fb",
		Stream:     true,
		AudioInput: true,
		Messages:   []Message{core.UserText("earlier"), core.AssistantText("ok"), voiceMsg},
	}, false)
	must.NoErr(t, err)
	drainStreamToDone(t, s1)
	s1.Close()

	if client.LastResponseID != "" {
		t.Fatalf("after WS->HTTP fallback ephemeral turn LastResponseID = %q, want empty", client.LastResponseID)
	}

	// Turn 2: subsequent typed turn over HTTP must NOT send previous_response_id or audio.
	s2, err := client.Stream(context.Background(), ResponsesRequest{
		Model:      "gpt-6.3-astra",
		SessionID:  "sess-fb",
		Stream:     true,
		AudioInput: true,
		Messages:   []Message{core.UserText("earlier"), core.AssistantText("ok"), core.UserText("dictated fallback"), core.AssistantText("done"), core.UserText("typed next")},
	}, false)
	must.NoErr(t, err)
	drainStreamToDone(t, s2)
	s2.Close()

	if len(httpCaptured) != 2 {
		t.Fatalf("captured %d HTTP requests, want 2", len(httpCaptured))
	}
	if httpCaptured[0].Store == nil || *httpCaptured[0].Store {
		t.Fatalf("fallback HTTP turn 1 must set store=false, got %s", string(httpCaptured[0].raw))
	}
	if httpCaptured[0].PreviousResponseID != "" {
		t.Fatalf("fallback HTTP turn 1 must omit previous_response_id, got %q", httpCaptured[0].PreviousResponseID)
	}
	if urls := httpCaptured[0].inputAudioURLs(t); len(urls) != 1 || urls[0] != wantAudioURL {
		t.Fatalf("fallback HTTP turn 1 audio urls = %v, want [%q]", urls, wantAudioURL)
	}
	if httpCaptured[1].PreviousResponseID != "" {
		t.Fatalf("turn 2 after fallback retained previous_response_id = %q", httpCaptured[1].PreviousResponseID)
	}
	if bytes.Contains(httpCaptured[1].raw, []byte(`"input_audio"`)) || bytes.Contains(httpCaptured[1].raw, []byte(core.VoiceHandoverInstruction)) {
		t.Fatalf("turn 2 after fallback leaked ephemeral handover: %s", string(httpCaptured[1].raw))
	}
}

func TestResponsesBatchedSteeringWireJSONPreservesAllCurrentClips(t *testing.T) {
	wavOld := testResponsesToneWAV(330)
	wav1 := testResponsesToneWAV(440)
	wav2 := testResponsesToneWAV(550)
	urlOld := responsesAudioURL(base64.StdEncoding.EncodeToString(wavOld))
	url1 := responsesAudioURL(base64.StdEncoding.EncodeToString(wav1))
	url2 := responsesAudioURL(base64.StdEncoding.EncodeToString(wav2))

	oldMsg := core.AttachVoiceHandover(core.UserText("initial"), wavOld, 250, core.VoiceHandoverInstruction)
	steer1 := core.AttachVoiceHandover(core.UserText("correction one"), wav1, 250, core.VoiceHandoverInstruction)
	steer2 := core.AttachVoiceHandover(core.UserText("correction two"), wav2, 250, core.VoiceHandoverInstruction)
	assistantCall := Message{
		Role:  RoleAssistant,
		Parts: []Part{{Type: PartToolCall, ToolCall: &ToolCall{ID: "call_1", Name: "run", Arguments: json.RawMessage(`{}`)}}},
	}
	toolResult := Message{
		Role:  RoleTool,
		Parts: []Part{{Type: PartToolResult, ToolResult: &core.ToolResult{ID: "call_1", Name: "run", Content: "ok"}}},
	}

	cases := []struct {
		name     string
		messages []Message
		wantURLs []string
	}{
		{
			name:     "voice plus voice batched steering",
			messages: []Message{oldMsg, assistantCall, toolResult, steer1, steer2},
			wantURLs: []string{url1, url2},
		},
		{
			name:     "voice plus typed batched steering",
			messages: []Message{oldMsg, assistantCall, toolResult, steer1, core.UserText("also format as json")},
			wantURLs: []string{url1},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got capturedHandoverWireRequest
			client := &ResponsesClient{
				BaseURL:                "http://responses.test/v1/responses",
				DisableServerState:     false,
				LastResponseID:         "resp_prev",
				responseStateSessionID: "sess-steer",
				HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						return nil, err
					}
					got = decodeCapturedHandoverWire(t, body)
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_steer\"}}\n\n")),
					}, nil
				})},
			}

			s, err := client.Stream(context.Background(), ResponsesRequest{
				Model:      "gpt-6.3-astra",
				SessionID:  "sess-steer",
				Stream:     true,
				AudioInput: true,
				Messages:   tc.messages,
			}, false)
			must.NoErr(t, err)
			drainStreamToDone(t, s)
			s.Close()

			if got.Store == nil || *got.Store {
				t.Fatalf("expected store=false, got %s", string(got.raw))
			}
			if got.PreviousResponseID != "" {
				t.Fatalf("expected no previous_response_id, got %q", got.PreviousResponseID)
			}
			if bytes.Contains(got.raw, []byte(urlOld)) {
				t.Fatal("historical ephemeral clip leaked onto wire")
			}
			urls := got.inputAudioURLs(t)
			if len(urls) != len(tc.wantURLs) {
				t.Fatalf("wire input_audio count = %d, want %d", len(urls), len(tc.wantURLs))
			}
			for i, want := range tc.wantURLs {
				if urls[i] != want {
					t.Fatalf("wire input_audio[%d] mismatch", i)
				}
			}
			if client.LastResponseID != "" {
				t.Fatalf("LastResponseID = %q, want cleared after ephemeral batched steering", client.LastResponseID)
			}
		})
	}
}
