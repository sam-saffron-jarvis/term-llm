package agyacp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/acp"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// Two PCM16 samples in a syntactically valid, synthetic mono WAV.
const wavFixture = "RIFF\x28\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\x04\x00\x00\x00\x00\x20\x00\xe0"

func TestVoiceACPWireAndHistory(t *testing.T) {
	p := fixtureProvider(t)
	t.Setenv("TERM_LLM_AGY_TEST_AUDIO", "1")
	if p.SupportsNativeAudioInput(t.Context(), "gemini-4-argon") || !p.SupportsNativeAudioInput(t.Context(), "gemini-4-neon-high") {
		t.Fatal("only verified models should accept audio")
	}
	if strings.Contains(logText(t), `"method":"session/new"`) {
		t.Fatal("cold capability check launched a conversation")
	}
	seed := request("ordinary prelude")
	_, err := drain(t, p, seed, "")
	must.NoErr(t, err)
	before, ok := p.ExportProviderState()
	if !ok {
		t.Fatal("ordinary session not exported")
	}
	voice := seed
	voice.Messages = append(voice.Messages, core.AttachVoiceHandover(user("voice transcript"), []byte(wavFixture), 1, "clarify from clip"))
	_, err = drain(t, p, voice, "")
	must.NoErr(t, err)
	after, ok := p.ExportProviderState()
	if !ok || string(before) != string(after) {
		t.Fatal("disposable native conversation replaced the durable session")
	}
	follow := voice
	follow.Messages = append(follow.Messages, core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartText, Text: "first answer"}}}, user("typed follow-up"))
	_, err = drain(t, p, follow, "")
	must.NoErr(t, err)

	var prompts []acp.PromptRequest
	for _, line := range strings.Split(strings.TrimSpace(logText(t)), "\n") {
		var entry struct {
			Method string
			Params json.RawMessage
		}
		must.NoErr(t, json.Unmarshal([]byte(line), &entry))
		if entry.Method == "session/prompt" {
			var prompt acp.PromptRequest
			must.NoErr(t, json.Unmarshal(entry.Params, &prompt))
			prompts = append(prompts, prompt)
		}
	}
	if len(prompts) != 3 || prompts[0].SessionID == prompts[1].SessionID || prompts[2].SessionID != prompts[0].SessionID {
		t.Fatalf("session isolation failed: %v", prompts)
	}
	want := base64.StdEncoding.EncodeToString([]byte(wavFixture))
	for i, prompt := range prompts {
		audio := 0
		for _, block := range prompt.Prompt {
			if block.Type == "audio" {
				audio++
				if block.MimeType != "audio/wav" || block.Data != want {
					t.Fatal("WAV changed in transit")
				}
			}
			if strings.Contains(block.Text, want) || (i != 1 && strings.Contains(block.Text, "clarify from clip")) {
				t.Fatal("voice material leaked into text/history")
			}
		}
		if (i == 1 && audio != 1) || (i != 1 && audio != 0) {
			t.Fatalf("prompt %d has %d audio blocks", i, audio)
		}
	}
}

func TestVoiceACPFallsBackWithoutNegotiatedAudio(t *testing.T) {
	p := fixtureProvider(t)
	if p.SupportsNativeAudioInput(t.Context(), "gemini-4-neon") {
		t.Fatal("legacy ACP handshake should deny cold audio handover")
	}
	req := request("real transcript")
	req.Messages[1] = core.AttachVoiceHandover(req.Messages[1], []byte(wavFixture), 1, "not sent on fallback")
	_, err := drain(t, p, req, "")
	must.NoErr(t, err)
	log := logText(t)
	if !strings.Contains(log, "real transcript") || strings.Contains(log, `"type":"audio"`) || strings.Contains(log, "not sent on fallback") {
		t.Fatal("fallback should send only the transcript")
	}
}

func TestInterruptedVoiceFencesTextAfterRestart(t *testing.T) {
	p := fixtureProvider(t)
	t.Setenv("TERM_LLM_AGY_TEST_AUDIO", "1")
	req := request("wait for abort")
	req.Messages[1] = core.AttachVoiceHandover(req.Messages[1], []byte(wavFixture), 1, "only once")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, err := p.Stream(ctx, req)
	must.NoErr(t, err)
	for {
		ev, err := s.Recv()
		must.NoErr(t, err)
		if ev.Type == core.EventTextDelta {
			break
		}
	}
	waitProviderState(t, p, func(turn *turn, _ providerState) bool { return turn != nil && turn.promptWritten })
	cancel()
	must.NoErr(t, s.Close())
	must.NoErr(t, p.Close())
	// A subsequent text-only attempt must not repeat a potentially executed tool.
	req.Messages = core.StripEphemeralMessages(req.Messages)
	other := fixtureProvider(t)
	other.root = p.root
	_, err = drain(t, other, req, "")
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("unguarded retry: %v", err)
	}
	if _, err := os.Stat(other.voiceFencePath(req.SessionID)); err != nil {
		t.Fatal(err)
	}
	_, err = drain(t, other, request("a new request"), "")
	must.NoErr(t, err)
	if _, err := os.Stat(other.voiceFencePath(req.SessionID)); !os.IsNotExist(err) {
		t.Fatalf("stale interrupted fence: %v", err)
	}
}

func TestVoiceACPDowngradeUsesOrdinaryCursor(t *testing.T) {
	p := fixtureProvider(t)
	seed := request("prior question")
	_, err := drain(t, p, seed, "")
	must.NoErr(t, err)
	id := p.state.SessionID
	p.audioCapability.Store(1) // probe succeeded, but the new process is older
	seed.Messages = append(seed.Messages, core.AttachVoiceHandover(user("sanitized fallback"), []byte(wavFixture), 1, "do not send"))
	_, err = drain(t, p, seed, "")
	must.NoErr(t, err)
	if p.state.SessionID != id || p.state.MessagesSent != len(seed.Messages) {
		t.Fatal("did not advance original cursor")
	}
	log := logText(t)
	if strings.Count(log, `"method":"session/prompt"`) != 2 || !strings.Contains(log, "sanitized fallback") || strings.Contains(log, `"type":"audio"`) || strings.Contains(log, "do not send") {
		t.Fatal("downgrade did not send exactly one sanitized prompt")
	}
}

func TestVoiceACPSameClipDoesNotRepeat(t *testing.T) {
	p := fixtureProvider(t)
	t.Setenv("TERM_LLM_AGY_TEST_AUDIO", "1")
	req := request("hear this")
	req.Messages[1] = core.AttachVoiceHandover(req.Messages[1], []byte(wavFixture), 1, "only once")
	_, err := drain(t, p, req, "")
	must.NoErr(t, err)
	if _, err := os.Stat(p.voiceFencePath(req.SessionID)); !os.IsNotExist(err) {
		t.Fatal("completed voice left a fence")
	}
	req.Messages = append(req.Messages, user("now steer"))
	_, err = drain(t, p, req, "")
	must.NoErr(t, err)
	if log := logText(t); strings.Count(log, `"type":"audio"`) != 1 || strings.Count(log, "only once") != 1 {
		t.Fatal("steering resent clip or instruction")
	}
}
