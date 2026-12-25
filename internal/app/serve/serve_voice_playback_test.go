package serve

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/serve/voicehandover"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/session/transcript"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestVoicePlaybackRequiresPersistedUserReceipt(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	path := filepath.Join(home, "history.db")
	store := sessiontest.Open(t, path)
	for _, id := range []string{"one", "other"} {
		must.NoErr(t, store.Create(ctx, &session.Session{ID: id, Provider: "mock", Model: "mock"}))
	}
	s := &serveServer{cfg: serveServerConfig{ui: true}, store: store}
	wav := buildServeTestWAV(.4, 123)
	clip, err := voicehandover.PrepareClip(ctx, "audio/wav", wav)
	must.NoErr(t, err)
	msg := core.UserText("Please listen")
	msg.VoiceInput = &core.VoiceInput{Source: "live"}
	msg = s.attachVoiceClip(ctx, msg, clip, core.LiveVoiceHandoverInstruction, true)
	key := msg.VoiceInput.PlaybackID
	if !playbackKey.MatchString(key) {
		t.Fatal("no playback key")
	}
	url := "/v1/sessions/one/voice/" + key
	request := func(method, path string) *httptest.ResponseRecorder {
		return webtest.Serve(s.auth(s.handleSessionByID), httptest.NewRequest(method, path, nil))
	}
	webtest.Status(t, request("GET", url), 404)
	_, err = runResponseRunPersistence(ctx, []core.Message{msg}, func(session.ResponseRunFence) (int64, error) { return 0, context.Canceled })
	if err != context.Canceled {
		t.Fatal("expected cancelled transcript write")
	}
	if _, err := os.Stat(filepath.Join(home, "term-llm", "transcript-audio", key)); !os.IsNotExist(err) {
		t.Fatal("cancelled turn wrote a recording")
	}
	_, err = runResponseRunPersistence(ctx, []core.Message{msg}, func(session.ResponseRunFence) (int64, error) {
		return store.AddMessageWithTranscriptRev(ctx, "one", session.NewMessage("one", msg, -1))
	})
	must.NoErr(t, err)
	// Mentioning an ID in ordinary content does not attach it.
	must.NoErr(t, store.AddMessage(ctx, "other", session.NewMessage("other", core.UserText(key), -1)))
	must.NoErr(t, store.Close())
	store = sessiontest.Open(t, path)
	s.store = session.NewLoggingStore(store, nil)
	// A Web runtime rebuilt from SQLite must retain the label across a later
	// full history write, without reconstituting the original prompt audio.
	sess, err := store.Get(ctx, "one")
	must.NoErr(t, err)
	rt := &serveRuntime{store: s.store}
	if !rt.restorePersistedHistory(ctx, sess) || len(rt.history) != 1 || core.HasEphemeralAudio(rt.history) || len(rt.history[0].Parts) != 1 {
		t.Fatal("unexpected restored model history")
	}
	_, err = transcript.WriteSnapshotWithRev(ctx, s.store, "one", append(rt.history, core.UserText("typed next")), false)
	must.NoErr(t, err)
	webtest.Status(t, request("GET", "/v1/sessions/other/voice/"+key), 404)
	webtest.Status(t, request("GET", url+"x"), 404)
	webtest.Status(t, request("POST", url), 405)
	s.cfg.requireAuth = true
	webtest.Status(t, request("GET", url), 401)
	s.cfg.requireAuth = false
	peer := linkeddevices.WithDevicePrincipal(httptest.NewRequest("GET", url, nil), linkeddevices.DevicePrincipal{DeviceID: "device", Scope: linkeddevices.ScopeWebV1})
	webtest.Status(t, webtest.Serve(s.handleSessionByID, peer), 403)
	s.cfg.identityHeader = "X-Identity"
	webtest.Status(t, request("GET", url), 403)
	s.cfg.identityHeader = ""
	r := httptest.NewRequest("GET", url, nil)
	r.Header.Set("Range", "bytes=0-1") // iOS media probe
	rr := webtest.Serve(s.handleSessionByID, r)
	webtest.Status(t, rr, 206)
	if rr.Body.String() != "RI" || rr.Header().Get("Content-Type") != "audio/wav" || !strings.Contains(rr.Header().Get("Cache-Control"), "no-store") || rr.Header().Get("Accept-Ranges") != "bytes" {
		t.Fatalf("invalid audio range: %v", rr.Header())
	}
	full := request("GET", url)
	webtest.Status(t, full, 200)
	if !bytes.Equal(full.Body.Bytes(), wav) {
		t.Fatal("recording changed across a restart")
	}
	must.NoErr(t, store.ResetMessages(ctx, "one", nil))
	webtest.Status(t, request("GET", url), 404)
}

func TestVoicePlaybackIsOptional(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	s := &serveServer{cfg: serveServerConfig{ui: true}, store: sessiontest.New(t)}
	clip, err := voicehandover.PrepareClip(ctx, "audio/wav", buildServeTestWAV(.5, 100))
	must.NoErr(t, err)
	attach := func(save bool) {
		msg := core.UserText("hi")
		msg.VoiceInput = &core.VoiceInput{Source: "dictation"}
		result := s.attachVoiceClip(ctx, msg, clip, core.VoiceHandoverInstruction, save)
		if result.VoiceInput.DurationMS != 100 || !core.HasEphemeralAudio([]core.Message{result}) {
			t.Fatal("optional playback changed model input")
		}
		if !save || s.cfg.identityHeader != "" {
			if result.CommitVoicePlayback != nil || result.VoiceInput.PlaybackID != "" {
				t.Fatal("staged audio outside durable owner chat")
			}
		} else {
			commitVoicePlaybacks([]core.Message{result})
			if _, err := voicehandover.ReadRecording(ctx, result.VoiceInput.PlaybackID, 100); err == nil {
				t.Fatal("unexpected recording after failed store")
			}
		}
	}
	attach(false)
	s.cfg.identityHeader = "X-Shared"
	attach(true)
	s.cfg.identityHeader = ""
	// Force the private directory creation to fail, even when running as root.
	must.NoErr(t, os.WriteFile(filepath.Join(home, "term-llm"), nil, 0600))
	attach(true)
}
