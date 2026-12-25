package core

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

func buildTestPCM16WAV(sampleRate int, durationMS int, amplitude float64) []byte {
	samples := sampleRate * durationMS / 1000
	dataLen := samples * 2
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(36+dataLen))
	buf.WriteString("WAVEfmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1)) // PCM
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1)) // mono
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate*2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(2))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(16))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(dataLen))
	for i := 0; i < samples; i++ {
		v := amplitude * math.Sin(2*math.Pi*440*float64(i)/float64(sampleRate))
		sample := int16(v * 32767)
		_ = binary.Write(&buf, binary.LittleEndian, sample)
	}
	return buf.Bytes()
}

func TestAttachAndStripVoiceHandoverPreservesExplicitUploads(t *testing.T) {
	explicit := Part{
		Type:     PartFile,
		FilePath: "/tmp/uploaded.wav",
		FileData: &ToolFileData{MediaType: WAVMediaType, Filename: "uploaded.wav", Base64: "AAAA"},
	}
	orig := Message{
		Role:  RoleUser,
		Parts: []Part{{Type: PartText, Text: "fix parser"}, explicit},
	}
	wav := buildTestPCM16WAV(24000, 250, 0.25)

	attached := AttachVoiceHandover(orig, wav, 250, VoiceHandoverInstruction)
	if len(orig.Parts) != 2 {
		t.Fatalf("AttachVoiceHandover mutated original parts: %d", len(orig.Parts))
	}
	if len(attached.Parts) != 4 {
		t.Fatalf("attached parts = %d, want 4", len(attached.Parts))
	}
	if !HasEphemeralAudio([]Message{attached}) {
		t.Fatal("expected HasEphemeralAudio = true")
	}
	if !HasNonEphemeralAudio([]Message{attached}) {
		t.Fatal("expected explicit audio upload to remain non-ephemeral")
	}

	stripped := StripEphemeralParts(attached)
	if len(stripped.Parts) != 2 {
		t.Fatalf("stripped parts = %d, want 2", len(stripped.Parts))
	}
	if stripped.Parts[0].Text != "fix parser" || stripped.Parts[1].FilePath != "/tmp/uploaded.wav" {
		t.Fatalf("stripped parts corrupted explicit content: %+v", stripped.Parts)
	}
	if HasEphemeralAudio([]Message{stripped}) {
		t.Fatal("ephemeral audio remained after StripEphemeralParts")
	}
}

func TestIsSilentWAV(t *testing.T) {
	cases := []struct {
		name   string
		wav    []byte
		silent bool
	}{
		{name: "zeros", wav: buildTestPCM16WAV(24000, 300, 0), silent: true},
		{name: "noise floor", wav: buildTestPCM16WAV(24000, 300, 0.001), silent: true},
		{name: "too short burst", wav: buildTestPCM16WAV(24000, 20, 0.4), silent: true},
		{name: "speech level tone", wav: buildTestPCM16WAV(24000, 300, 0.2), silent: false},
		{name: "invalid bytes", wav: []byte("not-a-wav"), silent: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsSilentWAV(tc.wav); got != tc.silent {
				t.Fatalf("IsSilentWAV() = %v, want %v", got, tc.silent)
			}
		})
	}
}
