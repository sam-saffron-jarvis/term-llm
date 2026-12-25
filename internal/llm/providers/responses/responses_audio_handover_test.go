package responses

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func testResponsesSpeechWAV() []byte {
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
		s := int16(0.25 * math.Sin(2*math.Pi*440*float64(i)/float64(sampleRate)) * 32767)
		_ = binary.Write(&buf, binary.LittleEndian, s)
	}
	return buf.Bytes()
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
		if len(req.Messages[0].Parts) != 1 || req.Messages[0].Parts[0].Text != "second turn" {
			t.Fatalf("unexpected fallback message parts: %+v", req.Messages[0].Parts)
		}
	})
}
