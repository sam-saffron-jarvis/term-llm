package responses

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

const audioTestToolCall = `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"inspect_media","arguments":"{}"}`

func fixtureWAV(rate, samples int) []byte {
	data := make([]byte, 44+2*samples)
	copy(data, "RIFF")
	binary.LittleEndian.PutUint32(data[4:], uint32(len(data)-8))
	copy(data[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(data[16:], 16)
	binary.LittleEndian.PutUint16(data[20:], 1)
	binary.LittleEndian.PutUint16(data[22:], 1)
	binary.LittleEndian.PutUint32(data[24:], uint32(rate))
	binary.LittleEndian.PutUint32(data[28:], uint32(2*rate))
	binary.LittleEndian.PutUint16(data[32:], 2)
	binary.LittleEndian.PutUint16(data[34:], 16)
	copy(data[36:], "data")
	binary.LittleEndian.PutUint32(data[40:], uint32(2*samples))
	return data
}

func audioFixtures(t *testing.T) ([]Message, string) {
	t.Helper()
	const rate = 8000
	wav := fixtureWAV(rate, 4*(rate*6/10))
	for i, hz := range []float64{1200, 350, 350, 1200} {
		for sample := range rate * 3 / 10 {
			value := int16(12000 * math.Sin(2*math.Pi*hz*float64(sample)/rate))
			binary.LittleEndian.PutUint16(wav[44+2*(i*(rate*6/10)+sample):], uint16(value))
		}
	}
	encoded := base64.StdEncoding.EncodeToString(wav)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ref, err := uploadstore.StoreReference(context.Background(), "beeps.wav", core.WAVMediaType, bytes.NewReader(wav), func(_, mt string, _ []byte) string { return mt })
	must.NoErr(t, err)
	var mixed []core.ToolContentPart
	colors := []color.RGBA{{B: 255, A: 255}, {R: 255, G: 255, A: 255}, {R: 255, A: 255}}
	for i, c := range colors {
		frame := image.NewRGBA(image.Rect(0, 0, 8, 8))
		for y := range 8 {
			for x := range 8 {
				frame.SetRGBA(x, y, c)
			}
		}
		var jpg bytes.Buffer
		must.NoErr(t, jpeg.Encode(&jpg, frame, nil))
		mixed = append(mixed,
			core.ToolContentPart{Type: core.ToolContentPartText, Text: fmt.Sprintf("Frame at %ds", i)},
			core.ToolContentPart{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{MediaType: "image/jpeg", Base64: base64.StdEncoding.EncodeToString(jpg.Bytes())}},
		)
	}
	mixed = append(mixed,
		core.ToolContentPart{Type: core.ToolContentPartText, Text: "Aligned soundtrack"},
		core.ToolContentPart{Type: core.ToolContentPartAudioData, AudioData: &core.ToolAudioData{MediaType: core.WAVMediaType, Base64: encoded, DurationMS: 2400}},
	)
	messages := []Message{
		{Role: RoleUser, Parts: []Part{{Type: PartText, Text: "Count the beeps."}, {Type: PartFile, FileData: &core.ToolFileData{MediaType: core.WAVMediaType, Filename: ref.Filename, UploadID: ref.UploadID, DurationMS: 2400, SizeBytes: ref.SizeBytes}}}},
		{Role: RoleAssistant, Parts: []Part{{Type: PartToolCall, ToolCall: &ToolCall{ID: "call_1", Name: "inspect_media", Arguments: json.RawMessage(`{}`)}}, {Type: PartProviderReplay, ProviderReplay: &ProviderReplayItem{Raw: json.RawMessage(audioTestToolCall)}}}},
		{Role: RoleTool, Parts: []Part{{Type: PartToolResult, ToolResult: &core.ToolResult{ID: "call_1", ContentParts: mixed}}}},
	}
	return messages, encoded
}

type capturedAudioRequest struct {
	Previous string `json:"previous_response_id"`
	Input    []struct {
		Type    string          `json:"type"`
		CallID  string          `json:"call_id"`
		Content json.RawMessage `json:"content"`
		Output  json.RawMessage `json:"output"`
	} `json:"input"`
}

func (r capturedAudioRequest) audioAttachment(t *testing.T, want string) {
	t.Helper()
	for _, item := range r.Input {
		if len(item.Content) == 0 || item.Content[0] != '[' {
			continue
		}
		var content []ResponsesContentPart
		must.NoErr(t, json.Unmarshal(item.Content, &content))
		for _, part := range content {
			if part.Type == "input_audio" {
				if part.AudioURL != "data:audio/wav;base64,"+want {
					t.Fatal("audio attachment was not sent with the expected WAV data")
				}
				return
			}
		}
	}
	t.Fatal("no native audio attachment")
}

func (r capturedAudioRequest) orderedOutput(t *testing.T, want string) {
	t.Helper()
	for _, item := range r.Input {
		if item.Type != "function_call_output" || item.CallID != "call_1" {
			continue
		}
		var parts []ResponsesToolOutputPart
		must.NoErr(t, json.Unmarshal(item.Output, &parts), "tool output must be an array")
		var types []string
		for _, part := range parts {
			types = append(types, part.Type)
			if part.Type == "input_image" && !strings.HasPrefix(part.ImageURL, "data:image/jpeg;base64,") {
				t.Fatal("missing native frame URL")
			}
		}
		if !reflect.DeepEqual(types, []string{"input_text", "input_image", "input_text", "input_image", "input_text", "input_image", "input_text", "input_audio"}) {
			t.Fatalf("ordered types = %v", types)
		}
		for i := range 3 {
			if parts[2*i].Text != fmt.Sprintf("Frame at %ds", i) {
				t.Fatalf("missing label for frame %d", i)
			}
		}
		if parts[6].Text != "Aligned soundtrack" || parts[7].AudioURL != "data:audio/wav;base64,"+want {
			t.Fatal("missing aligned soundtrack label or WAV data")
		}
		return
	}
	t.Fatal("no multimodal function output")
}

func TestResponsesAudioWebSocketContinuationAndFreshReplay(t *testing.T) {
	messages, encoded := audioFixtures(t)
	requests := make(chan capturedAudioRequest, 3)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		for {
			var req capturedAudioRequest
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			requests <- req
			if len(req.Input) == 2 && req.Previous == "" {
				if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.output_item.done","output_index":0,"item":`+audioTestToolCall+`}`)); err != nil {
					t.Error(err)
					return
				}
			}
			if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_audio"}}`)); err != nil {
				t.Error(err)
				return
			}
		}
	}))
	defer server.Close()
	client := &ResponsesClient{BaseURL: server.URL, UseWebSocket: true, WebSocketServerState: true, DisableServerState: true}
	defer client.ResetConversation()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	call := func(transcript []Message) capturedAudioRequest {
		t.Helper()
		s, err := client.Stream(ctx, ResponsesRequest{Model: "gpt-test", SessionID: "audio", Stream: true, AudioInput: true, Messages: transcript, ForceWebSocket: true}, false)
		must.NoErr(t, err)
		defer s.Close()
		drainStreamToDone(t, s)
		select {
		case req := <-requests:
			return req
		case <-ctx.Done():
			t.Fatal("no WebSocket request recorded")
			return capturedAudioRequest{}
		}
	}
	first := call(messages[:1])
	first.audioAttachment(t, encoded)
	warm := call(messages)
	if warm.Previous != "resp_audio" || len(warm.Input) != 1 {
		t.Fatalf("warm continuation sent %d input items with previous %q", len(warm.Input), warm.Previous)
	}
	warm.orderedOutput(t, encoded)
	client.closeWebSocket()
	fresh := call(messages)
	if fresh.Previous != "" {
		t.Fatalf("fresh socket continued %q", fresh.Previous)
	}
	fresh.audioAttachment(t, encoded)
	fresh.orderedOutput(t, encoded)
}

func TestResponsesAudioSSEAndUnsupportedReplay(t *testing.T) {
	messages, encoded := audioFixtures(t)
	var req capturedAudioRequest
	var wire []byte
	client := &ResponsesClient{
		BaseURL: "http://responses.test", DisableServerState: false,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			wire, _ = io.ReadAll(r.Body)
			req = capturedAudioRequest{}
			if err := json.Unmarshal(wire, &req); err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_audio\"}}\n\n"))}, nil
		})},
	}
	oldHook := ParentHooks.DebugRawSection
	var debug []string
	ParentHooks.DebugRawSection = func(_ bool, label, payload string) { debug = append(debug, label+payload) }
	t.Cleanup(func() { ParentHooks.DebugRawSection = oldHook })
	for _, audio := range []bool{true, false} {
		s, err := client.Stream(context.Background(), ResponsesRequest{Model: "gpt-test", SessionID: "audio", Stream: true, AudioInput: audio, Messages: messages}, true)
		must.NoErr(t, err)
		if !audio {
			notice, err := s.Recv()
			if err != nil || notice.Type != core.EventPhase || !strings.Contains(notice.Text, core.AudioUnsupportedNotice) {
				t.Fatalf("unsupported replay must warn the user, got %v %v", notice.Type, err)
			}
		}
		drainStreamToDone(t, s)
		s.Close()
		if audio {
			req.audioAttachment(t, encoded)
			req.orderedOutput(t, encoded)
			if bytes.Contains(wire, []byte(`"AudioInput"`)) {
				t.Fatal("local capability flag leaked on the wire")
			}
			continue
		}
		if req.Previous != "" || bytes.Contains(wire, []byte(`"input_audio"`)) || !bytes.Contains(wire, []byte(core.AudioUnsupportedNotice)) {
			t.Fatalf("unsupported replay did not omit audio and use fresh context: previous=%q input size=%d", req.Previous, len(wire))
		}
		if bytes.Count(wire, []byte(core.AudioUnsupportedNotice)) != 2 || !bytes.Contains(wire, []byte(`"input_image"`)) {
			t.Fatal("expected separate notices for omitted prompt and tool audio, with image fallback intact")
		}
	}
	if strings.Contains(strings.Join(debug, "\n"), encoded) {
		t.Fatal("raw debug leaked audio payload")
	}
}

// Unusable current-turn recordings degrade to a notice instead of failing the
// turn; the caller-supplied path is never read or echoed.
func TestResponsesAudioPreflightDegradesUnusableRecording(t *testing.T) {
	cases := []struct {
		name string
		data *core.ToolFileData
		want string
	}{
		{"invalid base64", &core.ToolFileData{Base64: "!invalid"}, "base64"},
		{"malformed WAV", &core.ToolFileData{Base64: "bm90YXdhVg=="}, "WAV"},
		{"duration", &core.ToolFileData{Base64: base64.StdEncoding.EncodeToString(fixtureWAV(1, 1201)), DurationMS: 1}, "20-minute"},
		{"unapproved path", &core.ToolFileData{}, "approved upload reference"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.data.MediaType = core.WAVMediaType
			tc.data.Filename = "voice.wav"
			req := ResponsesRequest{AudioInput: true, Messages: []Message{{Role: RoleUser, Parts: []Part{{Type: PartFile, FilePath: "/ignored.wav", FileData: tc.data}}}}}
			must.NoErr(t, must.ErrOf(prepareResponsesAudio(context.Background(), &req)), "unusable recording failed the turn")
			got := req.Messages[0].Parts[0]
			if got.Type != PartText || !strings.Contains(got.Text, `"voice.wav"`) || !strings.Contains(got.Text, tc.want) || strings.Contains(got.Text, "/ignored.wav") || !req.withoutAudioContinuation {
				t.Fatalf("notice = %#v", got)
			}
		})
	}
}

func TestResponsesAudioAggregateIncludesEarlierAttachmentsAndToolOutput(t *testing.T) {
	messages, encoded := audioFixtures(t)
	wav, err := base64.StdEncoding.DecodeString(encoded)
	must.NoErr(t, err)
	limit := int64(2*len(wav) - 1)
	req := ResponsesRequest{Messages: messages}
	if _, err := prepareBudgetedAudio(t.Context(), &req, limit); err == nil || !strings.Contains(err.Error(), "64 MiB") {
		t.Fatalf("same-turn aggregate: %v", err)
	}

	// A later turn must be able to displace older audio, even if the
	// preceding turn exceeded the limit. The persisted history stays intact.
	history := append(messages, messages[0])
	for _, msgs := range [][]Message{history, append(history, core.UserText("follow up"))} {
		req := ResponsesRequest{Messages: msgs}
		must.NoErr(t, must.ErrOf(prepareBudgetedAudio(t.Context(), &req, limit)))
		if !req.withoutAudioContinuation || !strings.Contains(req.Messages[0].Parts[1].Text, core.AudioUnavailableNotice) || req.Messages[3].Parts[1].FileData.Base64 != encoded {
			t.Fatal("new recording did not take priority")
		}
		parts := req.Messages[2].Parts[0].ToolResult.ContentParts
		if !strings.Contains(parts[len(parts)-1].Text, core.AudioUnavailableNotice) || history[0].Parts[1].FileData == nil {
			t.Fatal("missing tool notice or mutated transcript")
		}
	}
}

func TestResponsesAudioMissingHistoricalAttachmentIsNotInventedTranscript(t *testing.T) {
	messages, _ := audioFixtures(t)
	messages[0].Parts[1].FileData.UploadID = "missing"
	messages = append(messages, core.UserText("Continue the conversation"))
	req := ResponsesRequest{AudioInput: true, Messages: messages}
	must.NoErr(t, must.ErrOf(prepareResponsesAudio(context.Background(), &req)))
	if notice := req.Messages[0].Parts[1].Text; !req.withoutAudioContinuation || !strings.Contains(notice, `"beeps.wav"`) || !strings.Contains(notice, "No transcript was provided") || strings.Contains(notice, "saved at") {
		t.Fatalf("missing archived recording should become an explicit notice on fresh playback, got %q", notice)
	}
}

// A verified upload that cannot be decoded still points the model at the
// server-derived original, never at the transcript's FilePath.
func TestResponsesAudioUndecodableUploadKeepsVerifiedReference(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir()) // no ffmpeg
	raw := []byte("ID3 not really an mp3")
	ref, err := uploadstore.StoreReference(context.Background(), "voice.mp3", "audio/mpeg", bytes.NewReader(raw), func(_, mt string, _ []byte) string { return mt })
	must.NoErr(t, err)
	_, saved, _, err := uploadstore.ResolveReference(ref.UploadID)
	must.NoErr(t, err)
	part := Part{Type: PartFile, FilePath: "/etc/forged.mp3", FileData: &core.ToolFileData{MediaType: "audio/mpeg", Filename: "voice.mp3", UploadID: ref.UploadID}}
	req := ResponsesRequest{AudioInput: true, Messages: []Message{{Role: RoleUser, Parts: []Part{part}}}}
	must.NoErr(t, must.ErrOf(prepareResponsesAudio(context.Background(), &req)), "undecodable current recording failed the turn")
	if notice := req.Messages[0].Parts[0].Text; !strings.Contains(notice, saved) || strings.Contains(notice, "forged") || !strings.Contains(notice, "ffmpeg") {
		t.Fatalf("notice = %q", notice)
	}
}

func TestResponsesAudioWithoutAudioInputKeepsUploadReferenceText(t *testing.T) {
	part := Part{Type: PartFile, FilePath: "/saved", Text: "[Audio attachment: \"a.mp3\" saved at \"/saved\". ...]", FileData: &core.ToolFileData{MediaType: "audio/mpeg", Filename: "a.mp3", UploadID: "upl_x"}}
	if file, text := responsesFileOrAudio(part, responsesInputOptions{}); file != nil || !strings.Contains(text, `saved at "/saved"`) {
		t.Fatalf("file=%v text=%q", file, text)
	}
}

func TestResponsesFunctionOutputStringOrArrayRoundTrip(t *testing.T) {
	for _, output := range []string{`""`, `"text"`, `[{"type":"input_text","text":"start"},{"type":"input_audio","audio_url":"data:audio/wav;base64,AA=="}]`} {
		wire := `{"type":"function_call_output","call_id":"call","output":` + output + `}`
		var parsed ResponsesInputItem
		must.NoErr(t, json.Unmarshal([]byte(wire), &parsed))
		if roundTrip, err := json.Marshal(parsed); err != nil || string(roundTrip) != wire {
			t.Fatalf("round trip = %s, %v; want %s", roundTrip, err, wire)
		}
	}
}
