package session

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/providers/responses"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

func TestSQLiteRecordingStorageAndResume(t *testing.T) {
	const b64 = "UklGRjQAAABXQVZFZm10IBAAAAABAAEAQB8AAIA+AAACABAAZGF0YRAAAAAAAAAAAAAAAAAAAAAAAAAA" // 1 ms of PCM at 8 kHz.
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	raw, err := base64.StdEncoding.DecodeString(b64)
	must.NoErr(t, err)
	ctx := context.Background()
	ref, err := uploadstore.StoreReference(ctx, "sample.wav", core.WAVMediaType, bytes.NewReader(raw), func(_, mt string, _ []byte) string { return mt })
	must.NoErr(t, err)
	cfg := Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")}
	store, err := NewSQLiteStore(cfg)
	must.NoErr(t, err)
	defer func() { store.Close() }()
	sess := &Session{ID: "sess_audio", Provider: "mock", Model: "mock"}
	must.NoErr(t, store.Create(ctx, sess))
	data := &core.ToolAudioData{MediaType: core.WAVMediaType, Base64: b64, DurationMS: 999}
	messages := []core.Message{
		{Role: core.RoleUser, Parts: []core.Part{
			{Type: core.PartFile, FileData: &core.ToolFileData{MediaType: core.WAVMediaType, UploadID: ref.UploadID, Filename: ref.Filename, Base64: b64, DurationMS: 1, SizeBytes: ref.SizeBytes}},
		}},
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "call_audio", Name: "inspect_media"}}}},
		{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: "call_audio", ContentParts: []core.ToolContentPart{
			{Type: core.ToolContentPartText, Text: "before"},
			{Type: core.ToolContentPartAudioData, AudioData: data},
			{Type: core.ToolContentPartText, Text: "after"},
		}}}}},
	}
	for _, msg := range messages {
		must.NoErr(t, store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, msg, -1)))
	}
	// Repeated snapshots must not make a second blob or mutate active data.
	storage := NewMessage(sess.ID, messages[2], -1)
	storedJSON, err := storage.PartsJSONForStorage(false)
	if err != nil || strings.Contains(storedJSON, b64) || data.Base64 != b64 {
		t.Fatalf("tool storage duplicated binary or modified active audio: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(dataHome, "term-llm", "transcript-audio"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("private blob count = %d, err = %v", len(entries), err)
	}
	must.NoErr(t, store.Close())
	store, err = NewSQLiteStore(cfg)
	must.NoErr(t, err)
	resumed, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err)
	file := resumed[0].Parts[0].FileData
	result := resumed[2].Parts[0].ToolResult
	audio := result.ContentParts[1].AudioData
	if file.Base64 != "" || file.UploadID != ref.UploadID || audio.Base64 != "" || audio.BlobID == "" || audio.DurationMS != 1 || audio.SizeBytes != int64(len(raw)) {
		t.Fatal("resume did not preserve verified metadata and reference-only parts")
	}
	payloads := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Error(err)
		}
		payloads <- body
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resumed\"}}\n\n")
	}))
	defer server.Close()
	var replay []core.Message
	for i := range resumed {
		replay = append(replay, resumed[i].ToLLMMessage())
	}
	client := &responses.ResponsesClient{BaseURL: server.URL, HTTPClient: server.Client()}
	s, err := client.Stream(ctx, responses.ResponsesRequest{Stream: true, Messages: replay, AudioInput: true}, false)
	must.NoErr(t, err)
	defer s.Close()
	wire := <-payloads
	if bytes.Count(wire, []byte("data:audio/wav;base64,"+b64)) != 2 || !bytes.Contains(wire, []byte(`"text":"before"},{"type":"input_audio"`)) || !bytes.Contains(wire, []byte(`{"type":"input_text","text":"after"}`)) {
		t.Fatal("resumed audio was not rehydrated in order from both original and private blob")
	}
}
