package agyacp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"
	"weak"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// NativeAudioModels returns the verified agy model IDs for voice handover.
// ACP advertises audio for the whole process, not per model. In particular,
// seeing another model in the same picker is not evidence it accepts audio.
func NativeAudioModels() []string {
	return []string{
		"gemini-4-carbon", "gemini-4-hydrogen", "gemini-4-neon", "gemini-helium",
		"gemini-pro-orchestrator", "gemini-pro-orchestrator-neon",
	}
}

// Keep the entire ACP handover under the Web limit, even when multiple
// steering messages are combined into one prompt.
const voiceWAVBudget = 16 << 20

// IsNativeAudioModel recognizes verified ACP models and the driver's reasoning-effort suffixes.
func IsNativeAudioModel(model string) bool {
	base, _ := parseEffort(model)
	return slices.Contains(NativeAudioModels(), base)
}

// SupportsNativeAudioInput verifies the negotiated capability before the host
// asks for microphone bytes. On cold start, only initialize a disposable ACP
// process: do not create a native conversation or start inference.
func (p *Provider) SupportsNativeAudioInput(ctx context.Context, model string) bool {
	if !IsNativeAudioModel(model) {
		return false
	}
	if cached := p.audioCapability.Load(); cached != 0 {
		return cached > 0
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	probe := &Provider{root: p.root, route: p.route, env: p.env, ephemeral: true, command: p.command, timers: p.timers}
	if err := prepareRoot(probe.root); err != nil {
		return false
	}
	if err := probe.newSessionDir(); err != nil {
		return false
	}
	defer os.RemoveAll(probe.state.SessionDir)
	if err := writeConfig(probe.state.SessionDir, "", ""); err != nil {
		return false
	}
	proc, err := probe.startProcess(ctx)
	if err != nil {
		return false
	}
	defer proc.stop()
	return p.recordAudioCapability(proc)
}

func (p *Provider) recordAudioCapability(proc *process) bool {
	if proc.caps.PromptCapabilities.Audio {
		p.audioCapability.Store(1)
		return true
	}
	p.audioCapability.Store(-1)
	return false
}

// voicePromptMessages retains only valid, transient user WAVs in the unanswered
// tail. In particular, older/native history and text fallback must never get
// the WAV (even as a base64 text attachment) or its paired instruction.
func (p *Provider) voicePromptMessages(messages []core.Message, allowed bool) ([]core.Message, bool) {
	if !allowed || !core.HasEphemeralAudio(messages) {
		return core.StripEphemeralMessages(messages), false
	}
	start := len(messages)
	for start > 0 && messages[start-1].Role != core.RoleAssistant && messages[start-1].Role != core.RoleTool {
		start--
	}
	out := slices.Clone(core.StripEphemeralMessages(messages))
	budget, added := int64(voiceWAVBudget), false
	for i := start; i < len(messages); i++ {
		msg := messages[i]
		if msg.Role != core.RoleUser {
			continue
		}
		for _, part := range msg.Parts {
			if !part.Ephemeral || !core.IsAudioFilePart(part) || part.FileData.MediaType != core.WAVMediaType {
				continue
			}
			if _, sent := p.sentVoice[weak.Make(part.FileData)]; sent {
				continue
			}
			if budget <= 0 || len(part.FileData.Base64) > base64.StdEncoding.EncodedLen(int(budget)) {
				continue
			}
			wav, err := core.DecodeAudioBase64(part.FileData.Base64, budget)
			if err != nil {
				continue
			}
			if _, err := core.WAVDurationMS(wav); err != nil {
				continue
			}
			budget -= int64(len(wav))
			parts := slices.Clone(out[i].Parts)
			for _, instruction := range msg.Parts {
				if instruction.Ephemeral && instruction.Type == core.PartText {
					parts = append(parts, instruction)
				}
			}
			out[i].Parts = append(parts, part)
			added = true
			break
		}
	}
	return out, added
}

func (p *Provider) prepareVoicePrompt(req *core.Request, model string) (func(), error) {
	var withVoice bool
	req.Messages, withVoice = p.voicePromptMessages(req.Messages, p.audioCapability.Load() >= 0 && !p.temporary && !req.Ephemeral && IsNativeAudioModel(model))
	if !withVoice {
		return func() {}, nil
	}
	return p.beginVoiceSession(*req)
}

// beginVoiceSession isolates agy's native history for this one turn. ACP has
// no no-store prompt option: don't resume or export a conversation that heard
// the clip. The next ordinary turn uses the previous transcript cursor.
// Called with turnMu held, so the same Provider still owns cancellation/tools.
func (p *Provider) beginVoiceSession(req core.Request) (func(), error) {
	stable := stableMessages(req)

	p.restoreManifest(req.SessionID)
	if p.state.InFlight && p.state.PendingTranscriptID != "" && transcriptIDMatches(stable, len(stable), p.state.PendingTranscriptID) {
		return nil, fmt.Errorf("agy ACP previous turn was interrupted; refusing to retry the same prompt automatically")
	}
	p.stopProcess()
	p.releaseProfile()
	temporary, skipManifest := p.temporary, p.skipManifest
	parentDir, parentState := p.forkParentDir, p.forkParentState
	p.mu.Lock()
	saved := p.state
	p.voiceSaved = &saved
	p.state = providerState{VoiceTurn: true}
	p.forkParentDir, p.forkParentState = "", providerState{}
	p.mu.Unlock()
	p.temporary, p.skipManifest = true, true
	return func() {
		p.stopProcess()
		p.releaseProfile()
		if p.bridge != nil {
			ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
			_ = p.bridge.Stop(ctx)
			cancel()
			p.bridge = nil
		}
		p.mu.Lock()
		dir, id := p.state.SessionDir, p.state.SessionID
		resolved := !p.state.InFlight
		p.state = saved
		p.voiceSaved = nil
		p.forkParentDir, p.forkParentState = parentDir, parentState
		p.mu.Unlock()
		p.temporary, p.skipManifest = temporary, skipManifest
		if resolved {
			p.clearVoiceFence(req.SessionID)
		}
		p.removeTemporarySession(dir, id)
	}, nil
}

var errVoiceUnavailable = errors.New("ACP execution process did not negotiate audio")

// The engine strips successful handovers before continuing. Also suppress
// repeated input on direct stream reuse without retaining a pointer to the WAV.
func (p *Provider) rememberSentVoice(messages []core.Message) {
	p.sentVoice = make(map[weak.Pointer[core.ToolFileData]]struct{})
	for _, msg := range messages {
		for _, part := range msg.Parts {
			if part.Ephemeral && core.IsAudioFilePart(part) {
				p.sentVoice[weak.Make(part.FileData)] = struct{}{}
			}
		}
	}
}

// The temporary ACP manifest disappears with the recording. Keep only a
// pending transcript digest outside it so the ordinary interrupted-turn guard
// also covers retries without audio and provider recreation.
func (p *Provider) voiceFencePath(owner string) string {
	return filepath.Join(p.root, "voice-pending-"+digest([]byte(owner)))
}

func (p *Provider) checkVoiceFence(req core.Request) error {
	if p.temporary || req.Ephemeral {
		return nil
	}
	want := p.interruptedVoiceTurn
	if req.SessionID != "" {
		data, err := os.ReadFile(p.voiceFencePath(req.SessionID))
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		want = string(data)
	}
	if want == "" {
		return nil
	}
	if transcriptID(stableMessages(req)) == want {
		return fmt.Errorf("agy ACP previous audio turn was interrupted; refusing to retry the same prompt automatically; add a new user turn to continue")
	}
	p.clearVoiceFence(req.SessionID)
	return nil
}

func (p *Provider) fenceVoicePrompt(owner string) error {
	if owner == "" {
		p.interruptedVoiceTurn = p.state.PendingTranscriptID
		return nil
	}
	return writePrivate(p.voiceFencePath(owner), []byte(p.state.PendingTranscriptID))
}

func (p *Provider) clearVoiceFence(owner string) {
	if owner == "" {
		p.interruptedVoiceTurn = ""
		return
	}
	_ = os.Remove(p.voiceFencePath(owner))
}
