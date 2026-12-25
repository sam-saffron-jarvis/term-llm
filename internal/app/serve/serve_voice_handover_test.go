package serve

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/voicehandover"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/live"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	rp "github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func buildServeTestWAV(amplitude float64, durationMS int) []byte {
	const sampleRate = 24000
	samples := sampleRate * durationMS / 1000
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
		s := int16(amplitude * math.Sin(2*math.Pi*440*float64(i)/float64(sampleRate)) * 32767)
		_ = binary.Write(&buf, binary.LittleEndian, s)
	}
	return buf.Bytes()
}

type astraRecordingProvider struct {
	*mockprovider.MockProvider
	audioSupported bool
}

func (p *astraRecordingProvider) SupportsNativeAudioInput(context.Context, string) bool {
	return p.audioSupported
}

func newVoiceHandoverTestServer(t *testing.T, providerName, defaultModel string, audioSupported bool) (*serveServer, *astraRecordingProvider, session.Store) {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	store := sessiontest.New(t)
	provider := &astraRecordingProvider{
		MockProvider:   mockprovider.NewMockProvider(providerName),
		audioSupported: audioSupported,
	}
	cfg := &config.Config{
		DefaultProvider: providerName,
		Providers: map[string]config.ProviderConfig{
			providerName: {Model: defaultModel},
		},
		Live: config.LiveConfig{Enabled: true, Provider: config.LiveProviderChatGPT},
	}
	makeRT := func(model, provKey string) *serveRuntime {
		if model == "" {
			model = defaultModel
		}
		if provKey == "" {
			provKey = providerName
		}
		return &serveRuntime{
			provider:     provider,
			providerKey:  provKey,
			defaultModel: model,
			engine:       engine.NewEngine(provider, nil),
			store:        store,
		}
	}
	mgr := newServeSessionManager(time.Minute, 16, func(context.Context) (*serveRuntime, error) {
		return makeRT(defaultModel, providerName), nil
	})
	t.Cleanup(mgr.Close)

	srv := &serveServer{
		cfg:        serveServerConfig{ui: true},
		cfgRef:     cfg,
		sessionMgr: mgr,
		store:      store,
		shutdownCh: make(chan struct{}),
		runtimeFactory: func(_ context.Context, req serveRuntimeRequest) (*serveRuntime, error) {
			return makeRT(strings.TrimSpace(req.Model), strings.TrimSpace(req.Provider)), nil
		},
	}
	return srv, provider, store
}

func uploadDictationHandoverClip(t *testing.T, srv *serveServer, scope, clientMsgID, purpose string, wav []byte) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/voice-handover", bytes.NewReader(wav))
	req.Header.Set("Content-Type", "audio/wav")
	req.Header.Set(voicehandover.ScopeHeader, scope)
	req.Header.Set(voicehandover.ClientMessageIDHeader, clientMsgID)
	req.Header.Set(voicehandover.PurposeHeader, purpose)
	rr := webtest.Serve(srv.handleVoiceHandover, req)
	var out map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out
}

func assertVoiceInput(t *testing.T, srv *serveServer, saved []session.Message, want core.VoiceInput) {
	t.Helper()
	for i := range saved {
		m := &saved[i]
		if m.Role != core.RoleUser {
			continue
		}
		entry, ok := srv.sessionMessageEntryForMessage(m, sessionMessageProjectionIndex{})
		if !ok || entry.VoiceInput == nil {
			continue
		}
		got := *entry.VoiceInput
		id := got.PlaybackID
		got.PlaybackID = ""
		if got != want {
			continue
		}
		if want.DurationMS != 0 {
			if !playbackKey.MatchString(id) {
				t.Fatalf("missing %s recording", want.Source)
			}
			r := httptest.NewRequest(http.MethodGet, "/v1/sessions/"+m.SessionID+"/voice/"+id, nil)
			rr := webtest.Serve(srv.handleSessionByID, r)
			webtest.Status(t, rr, http.StatusOK)
			if !bytes.Equal(rr.Body.Bytes(), buildServeTestWAV(0.25, int(want.DurationMS))) {
				t.Fatal("playback differs from the sent mic clip")
			}
		} else if id != "" {
			t.Fatal("text-only input was playable")
		}

		prompt := m.ToLLMMessage()
		if prompt.VoiceInput != nil || core.HasPartType(prompt.Parts, core.PartVoiceInput) || core.HasEphemeralAudio([]core.Message{prompt}) {
			t.Fatal("voice metadata or audio replayed to provider")
		}
		return
	}
	t.Fatalf("missing persisted voice input: %+v", want)
}

func TestCapabilitiesAdvertisesVoiceHandoverDefaults(t *testing.T) {
	srv, _, _ := newVoiceHandoverTestServer(t, "openai", rp.Astra63, true)
	rr := webtest.Serve(srv.handleCapabilities, httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil))
	webtest.Status(t, rr, http.StatusOK)

	var body struct {
		VoiceHandover struct {
			Enabled           bool   `json:"enabled"`
			DefaultProvider   string `json:"default_provider"`
			DefaultModel      string `json:"default_model"`
			EligibleProviders map[string]struct {
				DefaultModel string   `json:"default_model"`
				Models       []string `json:"models"`
			} `json:"eligible_providers"`
		} `json:"voice_handover"`
	}
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &body))
	if !body.VoiceHandover.Enabled {
		t.Fatal("expected voice_handover.enabled = true")
	}
	if body.VoiceHandover.DefaultProvider != "openai" || body.VoiceHandover.DefaultModel != rp.Astra63 {
		t.Fatalf("unexpected defaults: %+v", body.VoiceHandover)
	}
	if !slices.Contains(body.VoiceHandover.EligibleProviders["agy-bin"].Models, "gemini-4-neon") {
		t.Fatal("expected built-in agy-bin to advertise Neon handover")
	}
	openaiEntry, ok := body.VoiceHandover.EligibleProviders["openai"]
	if !ok || openaiEntry.DefaultModel != rp.Astra63 || !slices.Contains(openaiEntry.Models, rp.Astra63) {
		t.Fatalf("unexpected eligible_providers.openai: %+v", openaiEntry)
	}
}

func TestVoiceHandoverEndpointAndTranscribeRejectPureSilence(t *testing.T) {
	srv, _, _ := newVoiceHandoverTestServer(t, "openai", rp.Astra63, true)
	silent := buildServeTestWAV(0, 300)

	code, body := uploadDictationHandoverClip(t, srv, "draft_s1", "cm1", voicehandover.PurposeResponse, silent)
	if code != http.StatusOK || body["skipped"] != true || body["reason"] != "silent" {
		t.Fatalf("silent /v1/voice-handover = %d %+v", code, body)
	}

	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	part, err := mw.CreateFormFile("file", "recording.wav")
	must.NoErr(t, err)
	_, err = part.Write(silent)
	must.NoErr(t, err)
	must.NoErr(t, mw.Close())

	req := httptest.NewRequest(http.MethodPost, "/v1/transcribe", &form)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rr := webtest.Serve(srv.handleTranscribe, req)
	webtest.Status(t, rr, http.StatusOK)
	var tr map[string]any
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &tr))
	if tr["text"] != "" {
		t.Fatalf("expected empty transcript on silent audio, got %#v", tr["text"])
	}
}

func TestDictationVoiceHandoverDraftAndExistingSessionEphemeral(t *testing.T) {
	srv, provider, store := newVoiceHandoverTestServer(t, "openai", rp.Astra63, true)
	provider.AddTextResponse("first reply").AddTextResponse("second reply").AddTextResponse("third reply")
	speech := buildServeTestWAV(0.25, 300)

	// 1. New conversation draft scope (draft_xxx).
	code, up := uploadDictationHandoverClip(t, srv, "draft_abc", "msg-1", voicehandover.PurposeResponse, speech)
	if code != http.StatusOK {
		t.Fatalf("upload status = %d body=%+v", code, up)
	}
	handoverID, _ := up["handover_id"].(string)
	if handoverID == "" {
		t.Fatalf("missing handover_id: %+v", up)
	}

	reqBody := map[string]any{
		"input":             "fix the parser",
		"client_message_id": "msg-1",
		"voice_handover_id": handoverID,
		"stream":            false,
	}
	rawBody, _ := json.Marshal(reqBody)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Term-LLM-UI-Version", "1")
	req.Header.Set(requestDraftIDHeader, "draft_abc")
	rr := webtest.Serve(srv.handleResponses, req)
	webtest.Status(t, rr, http.StatusOK)

	sessionID := rr.Header().Get("x-session-id")
	if sessionID == "" {
		t.Fatal("missing x-session-id header")
	}
	if len(provider.Requests) != 1 || !core.HasEphemeralAudio(provider.Requests[0].Messages) {
		t.Fatalf("expected turn 1 to receive ephemeral audio, got %d requests", len(provider.Requests))
	}

	// Durable SQLite transcript and runtime history must NOT contain ephemeral audio.
	saved, err := store.GetMessages(context.Background(), sessionID, 50, 0)
	must.NoErr(t, err)
	assertVoiceInput(t, srv, saved, core.VoiceInput{Source: "dictation", DurationMS: 300})
	for _, m := range saved {
		if core.HasEphemeralAudio([]core.Message{m.ToLLMMessage()}) || strings.Contains(m.TextContent, core.VoiceHandoverInstruction) {
			t.Fatalf("ephemeral handover leaked to SQLite transcript: %+v", m)
		}
	}
	rt, ok := srv.sessionMgr.Get(sessionID)
	if !ok {
		t.Fatal("runtime missing")
	}
	if core.HasEphemeralAudio(rt.history) {
		t.Fatal("ephemeral handover leaked to rt.history")
	}

	// 2. Follow-up typed turn must NOT replay turn 1's ephemeral audio.
	req2Body, _ := json.Marshal(map[string]any{
		"input":             "now run tests",
		"client_message_id": "msg-2",
		"stream":            false,
	})
	req2 := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(req2Body))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-Term-LLM-UI-Version", "1")
	req2.Header.Set("X-Term-LLM-Session-ID", sessionID)
	rr2 := webtest.Serve(srv.handleResponses, req2)
	webtest.Status(t, rr2, http.StatusOK)
	if len(provider.Requests) != 2 || core.HasEphemeralAudio(provider.Requests[1].Messages) {
		t.Fatal("unrelated later turn unexpectedly received ephemeral audio")
	}

	// 3. Existing session scope (sessionID) with fresh dictation handover.
	code3, up3 := uploadDictationHandoverClip(t, srv, sessionID, "msg-3", voicehandover.PurposeResponse, speech)
	if code3 != http.StatusOK {
		t.Fatalf("upload3 status = %d", code3)
	}
	req3Body, _ := json.Marshal(map[string]any{
		"input":             "check edge cases",
		"client_message_id": "msg-3",
		"voice_handover_id": up3["handover_id"],
		"stream":            false,
	})
	req3 := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(req3Body))
	req3.Header.Set("Content-Type", "application/json")
	req3.Header.Set("X-Term-LLM-UI-Version", "1")
	req3.Header.Set("X-Term-LLM-Session-ID", sessionID)
	rr3 := webtest.Serve(srv.handleResponses, req3)
	webtest.Status(t, rr3, http.StatusOK)
	if len(provider.Requests) != 3 || !core.HasEphemeralAudio(provider.Requests[2].Messages) {
		t.Fatal("existing session turn did not receive ephemeral audio")
	}
}

func TestDictationVoiceHandoverSkippedForUnsupportedModel(t *testing.T) {
	srv, provider, _ := newVoiceHandoverTestServer(t, "openai", "gpt-5.4", true)
	provider.AddTextResponse("text only")
	speech := buildServeTestWAV(0.25, 300)

	code, up := uploadDictationHandoverClip(t, srv, "draft_noaudio", "msg-u1", voicehandover.PurposeResponse, speech)
	if code != http.StatusOK {
		t.Fatalf("upload status = %d", code)
	}
	rawBody, _ := json.Marshal(map[string]any{
		"input":             "hello",
		"client_message_id": "msg-u1",
		"voice_handover_id": up["handover_id"],
		"stream":            false,
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Term-LLM-UI-Version", "1")
	req.Header.Set(requestDraftIDHeader, "draft_noaudio")
	rr := webtest.Serve(srv.handleResponses, req)
	webtest.Status(t, rr, http.StatusOK)

	if len(provider.Requests) != 1 || core.HasEphemeralAudio(provider.Requests[0].Messages) {
		t.Fatal("unsupported model received ephemeral audio")
	}
}

func TestDictationVoiceHandoverSteerEphemeral(t *testing.T) {
	srv, provider, store := newVoiceHandoverTestServer(t, "openai", rp.Astra63, true)
	tool := &blockingTool{started: make(chan struct{}), release: make(chan struct{})}
	reg := engine.NewToolRegistry()
	reg.Register(tool)
	makeToolRT := func() *serveRuntime {
		return &serveRuntime{
			provider:     provider,
			providerKey:  "openai",
			defaultModel: rp.Astra63,
			engine:       engine.NewEngine(provider, reg),
			store:        store,
		}
	}
	srv.sessionMgr = newServeSessionManager(time.Minute, 16, func(context.Context) (*serveRuntime, error) {
		return makeToolRT(), nil
	})
	t.Cleanup(srv.sessionMgr.Close)
	srv.runtimeFactory = func(context.Context, serveRuntimeRequest) (*serveRuntime, error) {
		return makeToolRT(), nil
	}

	provider.AddToolCall("tc_steer", "slow_check", map[string]any{}).AddTextResponse("steered reply")
	sessionID := "sess-dictation-steer"
	runDone := make(chan int, 1)
	go func() {
		body := `{"input":"run slow check","client_message_id":"init-steer","stream":true,"include_server_tools":true}`
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Term-LLM-UI-Version", "1")
		req.Header.Set("X-Term-LLM-Session-ID", sessionID)
		runDone <- webtest.Serve(srv.handleResponses, req).Code
	}()
	select {
	case <-tool.started:
	case <-time.After(3 * time.Second):
		t.Fatal("initial run did not reach blocking tool")
	}

	speech := buildServeTestWAV(0.25, 300)
	code, up := uploadDictationHandoverClip(t, srv, sessionID, "steer-msg-1", voicehandover.PurposeSteer, speech)
	if code != http.StatusOK {
		t.Fatalf("steer handover upload = %d %+v", code, up)
	}
	steerBody, _ := json.Marshal(map[string]any{
		"message":           "switch to json",
		"steering_id":       "steer-msg-1",
		"client_message_id": "steer-msg-1",
		"voice_handover_id": up["handover_id"],
		"delivery":          "steer",
	})
	steerReq := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+sessionID+"/interrupt", bytes.NewReader(steerBody))
	steerReq.Header.Set("Content-Type", "application/json")
	steerReq.Header.Set("X-Term-LLM-UI-Version", "1")
	webtest.Status(t, webtest.Serve(srv.handleSessionByID, steerReq), http.StatusOK)

	rt, ok := srv.sessionMgr.Get(sessionID)
	if !ok {
		t.Fatal("runtime missing")
	}
	for _, entry := range rt.engine.ListPendingSteering() {
		if core.HasEphemeralAudio([]core.Message{entry.Message}) {
			t.Fatal("ListPendingSteering leaked dictation handover audio")
		}
	}

	close(tool.release)
	select {
	case status := <-runDone:
		if status != http.StatusOK {
			t.Fatalf("run status = %d", status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("steered run did not complete")
	}

	if len(provider.Requests) < 2 || !core.HasEphemeralAudio(provider.Requests[1].Messages) {
		t.Fatal("dictation steer turn did not reach Astra with ephemeral audio")
	}
	if core.HasEphemeralAudio(rt.history) {
		t.Fatal("rt.history retained ephemeral audio after dictation steer")
	}
	saved, err := store.GetMessages(context.Background(), sessionID, 50, 0)
	must.NoErr(t, err)
	assertVoiceInput(t, srv, saved, core.VoiceInput{Source: "dictation", DurationMS: 300})
	for _, m := range saved {
		if core.HasEphemeralAudio([]core.Message{m.ToLLMMessage()}) || strings.Contains(m.TextContent, core.VoiceHandoverInstruction) {
			t.Fatalf("SQLite transcript retained ephemeral audio after dictation steer: %+v", m)
		}
	}
}

type blockingTool struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name:        "slow_check",
		Description: "blocks until released",
		Schema:      map[string]any{"type": "object", "properties": map[string]any{}},
	}
}
func (b *blockingTool) Preview(json.RawMessage) string { return "slow_check" }
func (b *blockingTool) Execute(ctx context.Context, _ json.RawMessage) (core.ToolOutput, error) {
	select {
	case <-b.started:
	default:
		close(b.started)
	}
	select {
	case <-b.release:
		return core.TextOutput("done"), nil
	case <-ctx.Done():
		return core.ToolOutput{}, ctx.Err()
	}
}

func TestLiveVoiceHandoverNegotiationTypedSuppressionAndMidCompletionSteering(t *testing.T) {
	speech := buildServeTestWAV(0.25, 300)

	t.Run("legacy client omitting audio_handover pays no handover wait", func(t *testing.T) {
		srv, provider, store := newVoiceHandoverTestServer(t, "openai", rp.Astra63, true)
		must.NoErr(t, store.Create(context.Background(), &session.Session{
			ID: "sess-legacy", Provider: "openai", ProviderKey: "openai", Model: rp.Astra63, Mode: session.ModeChat, Origin: session.OriginWeb,
		}))
		provider.AddTextResponse("delegated answer")
		liveSess := &stubLiveSession{events: make(chan live.Event, 16), closed: make(chan struct{})}
		srv.liveProviderFactory = func(config.LiveConfig) (live.Provider, error) { return &stubLiveProvider{session: liveSess}, nil }
		t.Cleanup(func() { srv.closeLiveSessions(context.Background()) })

		startReq := webtest.JSON(http.MethodPost, "/v1/live/sessions", `{"sdp":"v=0","session_id":"sess-legacy"}`)
		rr := webtest.Serve(srv.handleLiveSessions, startReq)
		webtest.Status(t, rr, http.StatusOK)
		var started map[string]any
		must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &started))
		if started["audio_handover"] == true {
			t.Fatalf("legacy start unexpectedly advertised audio_handover: %+v", started)
		}
		record, _ := srv.lookupLiveSession(started["live_id"].(string))

		t0 := time.Now()
		liveSess.events <- live.Event{Kind: live.EventDelegationCreated, DelegationID: "del-legacy", Text: "check status"}
		var terminal liveSessionEvent
		waitForLiveCondition(t, "legacy delegation terminal", func() bool {
			for _, ev := range liveEventSnapshot(record) {
				if ev.Type == liveEventDelegation && ev.Data["delegation_id"] == "del-legacy" &&
					(ev.Data["state"] == string(live.DelegationDone) || ev.Data["state"] == string(live.DelegationFailed)) {
					terminal = ev
					return true
				}
			}
			return false
		})
		if terminal.Data["state"] != string(live.DelegationDone) {
			t.Fatalf("legacy delegation terminal = %+v", terminal.Data)
		}
		if elapsed := time.Since(t0); elapsed > 900*time.Millisecond {
			t.Fatalf("legacy client waited %v (should not wait for audio handover)", elapsed)
		}
		for _, ev := range liveEventSnapshot(record) {
			if ev.Type == voicehandover.LiveEventRequested {
				t.Fatalf("legacy client received unexpected %s", voicehandover.LiveEventRequested)
			}
		}
		if len(provider.Requests) != 1 || core.HasEphemeralAudio(provider.Requests[0].Messages) {
			t.Fatal("legacy delegation should execute text-only")
		}
	})

	t.Run("negotiated live handover attaches audio, suppresses typed text, and steers active completion", func(t *testing.T) {
		srv, provider, store := newVoiceHandoverTestServer(t, "openai", rp.Astra63, true)
		tool := &blockingTool{started: make(chan struct{}), release: make(chan struct{})}
		reg := engine.NewToolRegistry()
		reg.Register(tool)
		makeToolRT := func() *serveRuntime {
			return &serveRuntime{
				provider:     provider,
				providerKey:  "openai",
				defaultModel: rp.Astra63,
				engine:       engine.NewEngine(provider, reg),
				store:        store,
			}
		}
		srv.sessionMgr = newServeSessionManager(time.Minute, 16, func(context.Context) (*serveRuntime, error) {
			return makeToolRT(), nil
		})
		t.Cleanup(srv.sessionMgr.Close)
		srv.runtimeFactory = func(context.Context, serveRuntimeRequest) (*serveRuntime, error) {
			return makeToolRT(), nil
		}

		// Turn 1 (normal streaming run) calls slow_check; while blocked, we launch Live
		// on the SAME session and speak a follow-up that steers Turn 1 with audio!
		provider.
			AddToolCall("tc_1", "slow_check", map[string]any{}).
			AddTextResponse("steered completion").
			AddTextResponse("typed live reply")

		liveSess := &stubLiveSession{events: make(chan live.Event, 16), closed: make(chan struct{})}
		srv.liveProviderFactory = func(config.LiveConfig) (live.Provider, error) { return &stubLiveProvider{session: liveSess}, nil }
		t.Cleanup(func() { srv.closeLiveSessions(context.Background()) })

		sessionID := "sess-active-live"
		// Start an active streaming response run on sessionID.
		runDone := make(chan int, 1)
		go func() {
			body := `{"input":"start long check","client_message_id":"init-1","stream":true,"include_server_tools":true}`
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Term-LLM-UI-Version", "1")
			req.Header.Set("X-Term-LLM-Session-ID", sessionID)
			rr := webtest.Serve(srv.handleResponses, req)
			runDone <- rr.Code
		}()
		select {
		case <-tool.started:
		case <-time.After(3 * time.Second):
			t.Fatal("active completion did not reach blocking tool")
		}

		// Launch Live on the SAME session while the completion is actively streaming.
		startReq := webtest.JSON(http.MethodPost, "/v1/live/sessions", `{"sdp":"v=0","session_id":"`+sessionID+`","audio_handover":true}`)
		startRR := webtest.Serve(srv.handleLiveSessions, startReq)
		webtest.Status(t, startRR, http.StatusOK)
		var started map[string]any
		must.NoErr(t, json.Unmarshal(startRR.Body.Bytes(), &started))
		if started["audio_handover"] != true {
			t.Fatalf("expected audio_handover echoed true: %+v", started)
		}
		liveID := started["live_id"].(string)
		record, _ := srv.lookupLiveSession(liveID)
		record.audioHandover.SetTimeout(3 * time.Second)

		// Speak a delegation while the completion is running -> must route as steering + request audio handover.
		liveSess.events <- live.Event{Kind: live.EventDelegationCreated, DelegationID: "del-steer", Text: "use json output"}

		var reqEvent liveSessionEvent
		waitForLiveCondition(t, "audio handover requested for live steering", func() bool {
			for _, ev := range liveEventSnapshot(record) {
				if ev.Type == voicehandover.LiveEventRequested && ev.Data["delegation_id"] == "del-steer" {
					reqEvent = ev
					return true
				}
			}
			return false
		})

		// Wrong request_id must be rejected with 409.
		badReq := httptest.NewRequest(http.MethodPost, "/v1/live/sessions/"+liveID+"/delegations/del-steer/audio", bytes.NewReader(speech))
		badReq.Header.Set("Content-Type", "audio/wav")
		badReq.Header.Set(voicehandover.LiveRequestIDHeader, "wrong-req-id")
		badReq.Header.Set(voicehandover.LiveSessionIDHeader, sessionID)
		webtest.Status(t, webtest.Serve(srv.handleLiveSessionByID, badReq), http.StatusConflict)

		// Valid audio upload settles the handover.
		goodReq := httptest.NewRequest(http.MethodPost, "/v1/live/sessions/"+liveID+"/delegations/del-steer/audio", bytes.NewReader(speech))
		goodReq.Header.Set("Content-Type", "audio/wav")
		goodReq.Header.Set(voicehandover.LiveRequestIDHeader, reqEvent.Data["request_id"].(string))
		goodReq.Header.Set(voicehandover.LiveSessionIDHeader, sessionID)
		webtest.Status(t, webtest.Serve(srv.handleLiveSessionByID, goodReq), http.StatusOK)

		rt, ok := srv.sessionMgr.Get(sessionID)
		if !ok {
			t.Fatal("runtime missing")
		}
		waitForLiveCondition(t, "steered delegation admitted", func() bool {
			return len(rt.engine.ListPendingSteering()) == 1
		})
		// The first Live request follows the Web task until its answer is spoken.
		for _, entry := range rt.engine.ListPendingSteering() {
			if core.HasEphemeralAudio([]core.Message{entry.Message}) {
				t.Fatal("ListPendingSteering leaked ephemeral audio")
			}
		}

		// Release blocking tool so turn 2 runs with the steered message + ephemeral audio.
		close(tool.release)
		select {
		case code := <-runDone:
			if code != http.StatusOK {
				t.Fatalf("active completion finished with status %d", code)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("active completion did not finish")
		}

		if len(provider.Requests) < 2 {
			t.Fatalf("provider requests = %d, want >= 2", len(provider.Requests))
		}
		if !core.HasEphemeralAudio(provider.Requests[1].Messages) {
			t.Fatal("steered Astra turn did not receive ephemeral live audio")
		}
		if core.HasEphemeralAudio(rt.history) {
			t.Fatal("ephemeral audio leaked into rt.history after steering")
		}
		saved, err := store.GetMessages(context.Background(), sessionID, 50, 0)
		must.NoErr(t, err)
		assertVoiceInput(t, srv, saved, core.VoiceInput{Source: "live", DurationMS: 300})
		for _, m := range saved {
			if core.HasEphemeralAudio([]core.Message{m.ToLLMMessage()}) || strings.Contains(m.TextContent, core.LiveVoiceHandoverInstruction) {
				t.Fatalf("ephemeral live audio leaked into durable SQLite transcript: %+v", m)
			}
		}

		waitForLiveCondition(t, "joined call received the answer", func() bool {
			liveSess.mu.Lock()
			defer liveSess.mu.Unlock()
			var heard strings.Builder
			for _, chunk := range liveSess.delegated {
				if chunk.Channel == live.ChannelSpeakable && !chunk.Progress {
					heard.WriteString(chunk.Text)
				}
			}
			return heard.String() == "steered completion"
		})
		// Now send typed input during Live -> next delegation must NOT request audio handover!
		textReq := webtest.JSON(http.MethodPost, "/v1/live/sessions/"+liveID+"/text", `{"text":"summarize that"}`)
		webtest.Status(t, webtest.Serve(srv.handleLiveSessionByID, textReq), http.StatusOK)

		liveSess.events <- live.Event{Kind: live.EventDelegationCreated, DelegationID: "del-typed", Text: "summarize that"}
		waitForLiveCondition(t, "typed live delegation done", func() bool {
			for _, ev := range liveEventSnapshot(record) {
				if ev.Type == liveEventDelegation && ev.Data["delegation_id"] == "del-typed" && ev.Data["state"] == string(live.DelegationDone) {
					return true
				}
			}
			return false
		})
		for _, ev := range liveEventSnapshot(record) {
			if ev.Type == voicehandover.LiveEventRequested && ev.Data["delegation_id"] == "del-typed" {
				t.Fatal("typed live input unexpectedly triggered audio handover request")
			}
		}
		if len(provider.Requests) < 3 || core.HasEphemeralAudio(provider.Requests[2].Messages) {
			t.Fatal("typed live delegation unexpectedly received ephemeral audio")
		}
	})

	idleHandover := func(t *testing.T, providerName, model string) {
		srv, provider, store := newVoiceHandoverTestServer(t, providerName, model, true)
		must.NoErr(t, store.Create(context.Background(), &session.Session{
			ID: "sess-live-idle", Provider: providerName, ProviderKey: providerName, Model: model, Mode: session.ModeChat, Origin: session.OriginWeb,
		}))
		provider.AddTextResponse("audio delegated reply").AddTextResponse("fallback text reply")
		liveSess := &stubLiveSession{events: make(chan live.Event, 16), closed: make(chan struct{})}
		srv.liveProviderFactory = func(config.LiveConfig) (live.Provider, error) { return &stubLiveProvider{session: liveSess}, nil }
		t.Cleanup(func() { srv.closeLiveSessions(context.Background()) })

		startReq := webtest.JSON(http.MethodPost, "/v1/live/sessions", `{"sdp":"v=0","session_id":"sess-live-idle","audio_handover":true}`)
		rr := webtest.Serve(srv.handleLiveSessions, startReq)
		webtest.Status(t, rr, http.StatusOK)
		var started map[string]any
		must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &started))
		liveID := started["live_id"].(string)
		record, _ := srv.lookupLiveSession(liveID)
		record.audioHandover.SetTimeout(3 * time.Second)

		// 1. Speech clip uploaded -> the driver gets ephemeral audio, stripped from history/DB.
		liveSess.events <- live.Event{Kind: live.EventDelegationCreated, DelegationID: "del-idle-1", Text: "check router"}
		var reqEv liveSessionEvent
		waitForLiveCondition(t, "idle delegation handover request", func() bool {
			for _, ev := range liveEventSnapshot(record) {
				if ev.Type == voicehandover.LiveEventRequested && ev.Data["delegation_id"] == "del-idle-1" {
					reqEv = ev
					return true
				}
			}
			return false
		})
		upReq := httptest.NewRequest(http.MethodPost, "/v1/live/sessions/"+liveID+"/delegations/del-idle-1/audio", bytes.NewReader(speech))
		upReq.Header.Set("Content-Type", "audio/wav")
		upReq.Header.Set(voicehandover.LiveRequestIDHeader, reqEv.Data["request_id"].(string))
		upReq.Header.Set(voicehandover.LiveSessionIDHeader, "sess-live-idle")
		webtest.Status(t, webtest.Serve(srv.handleLiveSessionByID, upReq), http.StatusOK)
		waitForLiveCondition(t, "idle delegation 1 done", func() bool {
			for _, ev := range liveEventSnapshot(record) {
				if ev.Type == liveEventDelegation && ev.Data["delegation_id"] == "del-idle-1" && ev.Data["state"] == string(live.DelegationDone) {
					return true
				}
			}
			return false
		})
		if len(provider.Requests) != 1 || !core.HasEphemeralAudio(provider.Requests[0].Messages) {
			t.Fatal("idle live delegation did not receive ephemeral audio")
		}
		saved, err := store.GetMessages(context.Background(), "sess-live-idle", 50, 0)
		must.NoErr(t, err)
		assertVoiceInput(t, srv, saved, core.VoiceInput{Source: "live", DurationMS: 300})
		for _, m := range saved {
			if core.HasEphemeralAudio([]core.Message{m.ToLLMMessage()}) {
				t.Fatal("ephemeral audio leaked to durable store on idle live delegation")
			}
		}

		// 2. Client reports {available:false} -> immediate text-only fallback, no prior audio replayed.
		liveSess.events <- live.Event{Kind: live.EventDelegationCreated, DelegationID: "del-idle-2", Text: "check logs"}
		var reqEv2 liveSessionEvent
		waitForLiveCondition(t, "idle delegation 2 handover request", func() bool {
			for _, ev := range liveEventSnapshot(record) {
				if ev.Type == voicehandover.LiveEventRequested && ev.Data["delegation_id"] == "del-idle-2" {
					reqEv2 = ev
					return true
				}
			}
			return false
		})
		noneReq := httptest.NewRequest(http.MethodPost, "/v1/live/sessions/"+liveID+"/delegations/del-idle-2/audio", strings.NewReader(`{"available":false}`))
		noneReq.Header.Set("Content-Type", "application/json")
		noneReq.Header.Set(voicehandover.LiveRequestIDHeader, reqEv2.Data["request_id"].(string))
		noneReq.Header.Set(voicehandover.LiveSessionIDHeader, "sess-live-idle")
		webtest.Status(t, webtest.Serve(srv.handleLiveSessionByID, noneReq), http.StatusOK)
		waitForLiveCondition(t, "idle delegation 2 done", func() bool {
			for _, ev := range liveEventSnapshot(record) {
				if ev.Type == liveEventDelegation && ev.Data["delegation_id"] == "del-idle-2" && ev.Data["state"] == string(live.DelegationDone) {
					return true
				}
			}
			return false
		})
		if len(provider.Requests) != 2 || core.HasEphemeralAudio(provider.Requests[1].Messages) {
			t.Fatal("unavailable fallback unexpectedly received ephemeral audio")
		}
		saved, err = store.GetMessages(t.Context(), "sess-live-idle", 50, 0)
		must.NoErr(t, err)
		assertVoiceInput(t, srv, saved, core.VoiceInput{Source: "live", Reason: "unavailable"})
	}
	t.Run("idle Astra handover and unavailable fallback", func(t *testing.T) {
		idleHandover(t, "openai", rp.Astra63)
	})
	t.Run("idle Neon handover and unavailable fallback", func(t *testing.T) {
		idleHandover(t, "agy-bin", "gemini-4-neon-high")
	})

	t.Run("session switch abandons pending handover cleanly", func(t *testing.T) {
		srv, _, _ := newVoiceHandoverTestServer(t, "openai", rp.Astra63, true)
		record := newLiveSession("live-switch-handover", "sess-a")
		record.audioHandover.SetEnabled(true)
		record.audioHandover.SetTimeout(2 * time.Second)
		must.NoErr(t, srv.registerLiveSession(record))

		var wg sync.WaitGroup
		wg.Add(1)
		var gotClip bool
		go func() {
			defer wg.Done()
			_, gotClip = record.requestDelegationAudio(context.Background(), "sess-a", "del-old")
		}()

		waitForLiveCondition(t, "handover entry registered", func() bool {
			return record.audioHandover.HasEntry("del-old")
		})
		_, err := srv.rebindLiveSession(record, liveSwitchTarget{SessionID: "sess-b", Number: 2, Title: "B"})
		must.NoErr(t, err)
		wg.Wait()
		if gotClip {
			t.Fatal("expected switched-away session handover to be abandoned without audio")
		}
	})

	_ = io.EOF
}
