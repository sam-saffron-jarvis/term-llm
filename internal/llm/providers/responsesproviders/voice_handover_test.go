package responsesproviders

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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/openaiapi"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func testProviderSpeechWAV(hz float64) []byte {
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

type capturedProviderWire struct {
	raw                []byte
	Store              *bool    `json:"store,omitempty"`
	PreviousResponseID string   `json:"previous_response_id,omitempty"`
	Include            []string `json:"include,omitempty"`
}

func TestOpenAIProviderAstraEphemeralVoiceHandoverHTTPNoStoreOrContinuation(t *testing.T) {
	wav := testProviderSpeechWAV(440)
	wantAudioB64 := base64.StdEncoding.EncodeToString(wav)

	var captured []capturedProviderWire
	turn := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var req capturedProviderWire
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("decoding handover request: %v", err)
			return
		}
		req.raw = body
		captured = append(captured, req)

		id := fmt.Sprintf("resp_oai_%d", turn)
		turn++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":%q}}\n\n", id)
	}))
	defer server.Close()

	provider := &OpenAIProvider{
		apiKey:   "test-key",
		model:    Astra63,
		endpoint: openaiapi.Endpoint{BaseURL: openaiapi.DefaultBaseURL},
		responsesClient: &ResponsesClient{
			BaseURL:            server.URL,
			GetAuthHeader:      func() string { return "Bearer test-key" },
			HTTPClient:         server.Client(),
			DisableServerState: false,
		},
	}

	call := func(msgs []Message) {
		t.Helper()
		s, err := provider.Stream(context.Background(), Request{
			Model:     Astra63,
			SessionID: "oai-handover-http",
			Messages:  msgs,
		})
		must.NoErr(t, err)
		defer s.Close()
		drainStreamToDone(t, s)
	}

	// Turn 0: typed turn establishes resp_oai_0.
	call([]Message{UserText("first typed")})
	// Turn 1: ephemeral voice handover turn.
	voice1 := core.AttachVoiceHandover(UserText("spoken request"), wav, 250, core.VoiceHandoverInstruction)
	call([]Message{UserText("first typed"), AssistantText("reply 0"), voice1})
	// Turn 2: subsequent typed turn (clean transcript).
	turn2 := []Message{UserText("first typed"), AssistantText("reply 0"), UserText("spoken request"), AssistantText("reply 1"), UserText("second typed")}
	call(turn2)
	// Turn 3: next typed turn resumes normal continuation from clean resp_oai_2.
	turn3 := append(append([]Message(nil), turn2...), AssistantText("reply 2"), UserText("third typed"))
	call(turn3)

	if len(captured) != 4 {
		t.Fatalf("captured %d requests, want 4", len(captured))
	}

	// Turn 1 must disable provider storage, omit previous_response_id, keep encrypted reasoning, and include the clip.
	r1 := captured[1]
	if r1.Store == nil || *r1.Store {
		t.Fatalf("OpenAI Astra voice handover turn must send store=false, got %s", string(r1.raw))
	}
	if r1.PreviousResponseID != "" {
		t.Fatalf("OpenAI Astra voice handover turn must omit previous_response_id, got %q", r1.PreviousResponseID)
	}
	if !slices.Contains(r1.Include, "reasoning.encrypted_content") {
		t.Fatalf("OpenAI Astra voice handover turn missing encrypted reasoning include: %v", r1.Include)
	}
	if !bytes.Contains(r1.raw, []byte("data:audio/wav;base64,"+wantAudioB64)) {
		t.Fatal("OpenAI Astra voice handover turn missing WAV payload")
	}

	// Turn 2 must NOT chain from resp_oai_1 (or stale resp_oai_0) and must carry no clip or instruction.
	r2 := captured[2]
	if r2.PreviousResponseID != "" {
		t.Fatalf("typed turn after voice handover sent previous_response_id = %q", r2.PreviousResponseID)
	}
	if bytes.Contains(r2.raw, []byte(`"input_audio"`)) || bytes.Contains(r2.raw, []byte(core.VoiceHandoverInstruction)) {
		t.Fatalf("typed turn after voice handover leaked ephemeral audio: %s", string(r2.raw))
	}
	if r2.Store != nil {
		t.Fatalf("typed turn after voice handover unexpectedly forced store=%v", *r2.Store)
	}

	// Turn 3 resumes normal continuation from clean resp_oai_2.
	if captured[3].PreviousResponseID != "resp_oai_2" {
		t.Fatalf("turn 3 previous_response_id = %q, want resp_oai_2", captured[3].PreviousResponseID)
	}
}

func TestChatGPTProviderAstraInputsIgnoresHistoricalAndDetectsBatchedSteering(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	origClient := chatGPTHTTPClient
	t.Cleanup(func() { chatGPTHTTPClient = origClient })

	var catalogHits atomic.Int32
	chatGPTHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		catalogHits.Add(1)
		body := `{"models":[{"slug":"gpt-6.3-astra","input_modalities":["text","image","audio"],"supported_reasoning_levels":[{"effort":"high"}]}]}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})}

	provider := NewChatGPTProviderWithCreds(&credentials.ChatGPTCredentials{
		AccessToken: "test-token",
		AccountID:   "acct-handover",
		ExpiresAt:   time.Now().Add(time.Hour).Unix(),
	}, Astra63)

	wav := testProviderSpeechWAV(440)
	voiceMsg := core.AttachVoiceHandover(UserText("spoken"), wav, 250, core.VoiceHandoverInstruction)
	assistantCall := Message{
		Role:  RoleAssistant,
		Parts: []Part{{Type: core.PartToolCall, ToolCall: &ToolCall{ID: "call_1", Name: "run", Arguments: json.RawMessage(`{}`)}}},
	}
	toolResult := Message{
		Role:  core.RoleTool,
		Parts: []Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: "call_1", Name: "run", Content: "ok"}}},
	}

	// Historical-only ephemeral audio before assistant/tool must not enable audio or fetch catalog.
	audioInput, err := provider.astraInputs(context.Background(), Request{
		Messages: []Message{voiceMsg, assistantCall, toolResult},
	}, Astra63)
	must.NoErr(t, err)
	if audioInput {
		t.Fatal("expected audioInput = false for historical-only ephemeral audio")
	}
	if catalogHits.Load() != 0 {
		t.Fatalf("expected 0 catalog requests for historical-only ephemeral audio, got %d", catalogHits.Load())
	}

	// Batched steering (voice + typed) after assistant/tool must detect current-turn ephemeral audio.
	steerVoice := core.AttachVoiceHandover(UserText("correction"), wav, 250, core.VoiceHandoverInstruction)
	audioInput, err = provider.astraInputs(context.Background(), Request{
		Messages: []Message{voiceMsg, assistantCall, toolResult, steerVoice, UserText("typed addition")},
	}, Astra63)
	must.NoErr(t, err)
	if !audioInput {
		t.Fatal("expected audioInput = true for batched voice+typed steering")
	}
	if catalogHits.Load() != 1 {
		t.Fatalf("expected 1 catalog request for current batched steering, got %d", catalogHits.Load())
	}
}
