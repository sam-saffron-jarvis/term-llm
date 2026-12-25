package core

import (
	"encoding/base64"
	"encoding/binary"
	"math"
	"slices"
)

// VoiceInput describes the input assembled by the host, not a delivery or
// billing acknowledgement. DurationMS is set only for an attached clip.
type VoiceInput struct {
	Source     string `json:"source"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	Reason     string `json:"reason,omitempty"`
	PlaybackID string `json:"playback_id,omitempty"` // Private transcript recording, never a provider attachment.
}

const (
	// VoiceHandoverInstruction guides an audio-capable executing model when
	// ephemeral microphone audio is supplied alongside a dictated transcript.
	VoiceHandoverInstruction = "Original spoken microphone audio for this user message is attached alongside the transcript. Use the audio to resolve transcription errors, names, or phrasing, while honoring any explicit text edits or additions in the message text."

	// LiveVoiceHandoverInstruction guides an audio-capable executing model when
	// ephemeral microphone audio is supplied alongside a live voice delegation.
	LiveVoiceHandoverInstruction = "A microphone clip accompanies this live request and may be partial. Use it to clarify transcription errors, names, or phrasing. Follow the delegated request, not unrelated speech."
)

// AttachVoiceHandover returns a shallow copy of msg with an ephemeral handover
// instruction and native WAV audio part appended. Explicit uploaded files and
// the original message slice are never modified.
func AttachVoiceHandover(msg Message, wav []byte, durationMS int64, instruction string) Message {
	if len(wav) == 0 {
		return msg
	}
	if instruction == "" {
		instruction = VoiceHandoverInstruction
	}
	out := msg
	parts := make([]Part, 0, len(msg.Parts)+2)
	parts = append(parts, msg.Parts...)
	parts = append(parts,
		Part{
			Type:      PartText,
			Text:      instruction,
			Ephemeral: true,
		},
		Part{
			Type:      PartFile,
			Ephemeral: true,
			FileData: &ToolFileData{
				MediaType:  WAVMediaType,
				Base64:     base64.StdEncoding.EncodeToString(wav),
				Filename:   "voice-handover.wav",
				SizeBytes:  int64(len(wav)),
				DurationMS: durationMS,
			},
		},
	)
	out.Parts = parts
	return out
}

// StripEphemeralParts removes turn-only handover parts so they are never
// written to transcripts, queues, history snapshots, or later turns.
func StripEphemeralParts(msg Message) Message {
	hasEphemeral := false
	for _, part := range msg.Parts {
		if part.Ephemeral {
			hasEphemeral = true
			break
		}
	}
	if !hasEphemeral {
		return msg
	}
	out := msg
	out.Parts = make([]Part, 0, len(msg.Parts))
	for _, part := range msg.Parts {
		if part.Ephemeral {
			continue
		}
		out.Parts = append(out.Parts, part)
	}
	return out
}

// StripEphemeralMessages strips ephemeral parts from every message in msgs.
// When no ephemeral parts exist, msgs is returned as-is without copying.
func StripEphemeralMessages(msgs []Message) []Message {
	for i, msg := range msgs {
		stripped := StripEphemeralParts(msg)
		if len(stripped.Parts) != len(msg.Parts) {
			out := slices.Clone(msgs)
			out[i] = stripped
			for j := i + 1; j < len(out); j++ {
				out[j] = StripEphemeralParts(out[j])
			}
			return out
		}
	}
	return msgs
}

// HasEphemeralAudio reports whether any message carries an ephemeral audio part.
func HasEphemeralAudio(messages []Message) bool {
	for _, msg := range messages {
		if msg.Role != RoleUser {
			continue
		}
		for _, part := range msg.Parts {
			if part.Ephemeral && IsAudioFilePart(part) {
				return true
			}
		}
	}
	return false
}

// HasNonEphemeralAudio reports whether any message carries a durable user audio
// attachment or tool-result audio part.
func HasNonEphemeralAudio(messages []Message) bool {
	for _, msg := range messages {
		for _, part := range msg.Parts {
			if msg.Role == RoleUser && !part.Ephemeral && IsAudioFilePart(part) {
				return true
			}
			if msg.Role == RoleTool && part.Type == PartToolResult && part.ToolResult != nil {
				for _, item := range part.ToolResult.ContentParts {
					if item.Type == ToolContentPartAudioData {
						return true
					}
				}
			}
		}
	}
	return false
}

// IsSilentWAV reports whether a validated PCM/float WAV recording contains only
// silence or negligible noise-floor energy.
func IsSilentWAV(raw []byte) bool {
	if !HasWAVHeader(raw) || int64(binary.LittleEndian.Uint32(raw[4:8]))+8 != int64(len(raw)) {
		return true
	}
	var format uint16
	var channels, rate, bits, align int64
	var data []byte
	for chunks := raw[12:]; len(chunks) >= 8; {
		n := int64(binary.LittleEndian.Uint32(chunks[4:8]))
		end := 8 + n + n%2
		if end > int64(len(chunks)) {
			return true
		}
		switch string(chunks[:4]) {
		case "fmt ":
			fmtChunk := chunks[8 : 8+n]
			if len(fmtChunk) < 16 {
				return true
			}
			format = binary.LittleEndian.Uint16(fmtChunk[0:2])
			channels = int64(binary.LittleEndian.Uint16(fmtChunk[2:4]))
			rate = int64(binary.LittleEndian.Uint32(fmtChunk[4:8]))
			align = int64(binary.LittleEndian.Uint16(fmtChunk[12:14]))
			bits = int64(binary.LittleEndian.Uint16(fmtChunk[14:16]))
			if format == 0xfffe && len(fmtChunk) >= 40 {
				format = binary.LittleEndian.Uint16(fmtChunk[24:26])
			}
		case "data":
			data = chunks[8 : 8+n]
		}
		chunks = chunks[end:]
	}
	if len(data) == 0 || rate == 0 || channels == 0 || align == 0 || int64(len(data))%align != 0 {
		return true
	}
	return !wavHasSpeechEnergy(format, bits, channels, rate, data)
}

func wavHasSpeechEnergy(format uint16, bits, channels, rate int64, data []byte) bool {
	const (
		minPeak         = 0.012 // ~-38 dBFS peak floor
		minFrameRMS     = 0.006 // ~-44 dBFS active frame RMS
		frameWindowMS   = 20
		minActiveFrames = 3 // >= 60ms of non-silent audio
	)
	bytesPerSample := bits / 8
	frameStride := channels * bytesPerSample
	if bytesPerSample <= 0 || frameStride <= 0 {
		return false
	}
	samplesPerWindow := max(int(rate*frameWindowMS/1000), 1)
	totalFrames := len(data) / int(frameStride)
	if totalFrames == 0 {
		return false
	}

	var peak float64
	activeFrames := 0
	for start := 0; start < totalFrames; start += samplesPerWindow {
		end := min(start+samplesPerWindow, totalFrames)
		var sumSq float64
		count := 0
		for frame := start; frame < end; frame++ {
			offset := frame * int(frameStride)
			s := readWAVSample(format, bits, data[offset:offset+int(bytesPerSample)])
			if a := math.Abs(s); a > peak {
				peak = a
			}
			sumSq += s * s
			count++
		}
		if count > 0 && math.Sqrt(sumSq/float64(count)) >= minFrameRMS {
			activeFrames++
		}
	}
	return peak >= minPeak && activeFrames >= minActiveFrames
}

func readWAVSample(format uint16, bits int64, b []byte) float64 {
	switch format {
	case 1: // PCM
		switch bits {
		case 8:
			return (float64(b[0]) - 128.0) / 128.0
		case 16:
			return float64(int16(binary.LittleEndian.Uint16(b))) / 32768.0
		case 24:
			v := int32(b[0]) | int32(b[1])<<8 | int32(b[2])<<16
			if v&0x800000 != 0 {
				v |= ^0xffffff
			}
			return float64(v) / 8388608.0
		case 32:
			return float64(int32(binary.LittleEndian.Uint32(b))) / 2147483648.0
		}
	case 3: // IEEE float
		switch bits {
		case 32:
			return float64(math.Float32frombits(binary.LittleEndian.Uint32(b)))
		case 64:
			return math.Float64frombits(binary.LittleEndian.Uint64(b))
		}
	}
	return 0
}
