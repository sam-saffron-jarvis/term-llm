package uploads

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestAudioReferencePartResolvesWithoutSerializingBytes(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	raw, err := base64.StdEncoding.DecodeString("UklGRjQAAABXQVZFZm10IBAAAAABAAEAQB8AAIA+AAACABAAZGF0YRAAAAAAAAAAAAAAAAAAAAAAAAAA")
	must.NoErr(t, err)
	ref, err := StoreReference(context.Background(), "voice.wav", "application/octet-stream", bytes.NewReader(raw))
	must.NoErr(t, err)
	id, _ := json.Marshal(ref.UploadID)
	part, err := ParseReferencePart(map[string]json.RawMessage{"type": json.RawMessage(`"input_upload"`), "upload_id": id})
	must.NoErr(t, err)
	if !core.IsAudioFilePart(part) || part.FileData.Base64 != "" || part.FileData.MediaType != core.WAVMediaType || part.FileData.DurationMS != 1 || part.FileData.UploadID != ref.UploadID || part.FileData.SizeBytes != int64(len(raw)) {
		t.Fatalf("reference part = %#v", part.FileData)
	}
}

// A recording that cannot be prepared (malformed, or ffmpeg missing for
// compressed audio) is still uploaded and attached as a file reference.
func TestStoreAudioPartKeepsUnpreparedRecordingAsReference(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir()) // no ffmpeg
	for _, tc := range []struct{ name, mediaType string }{
		{"bad.wav", core.WAVMediaType},
		{"voice.mp3", "audio/mpeg"},
	} {
		raw := []byte("RIFF")
		if tc.mediaType != core.WAVMediaType {
			raw = []byte("ID3 not really an mp3")
		}
		part, err := StoreAudioPart(context.Background(), tc.name, tc.mediaType, raw)
		if err != nil {
			t.Fatalf("%s: upload failed: %v", tc.name, err)
		}
		if part.FilePath == "" || part.FileData.UploadID == "" || part.FileData.DurationMS != 0 {
			t.Fatalf("%s: part = %#v", tc.name, part)
		}
		if !strings.Contains(part.Text, part.FilePath) || !strings.Contains(part.Text, "could not be prepared") {
			t.Fatalf("%s: text = %q, want saved file reference", tc.name, part.Text)
		}
		if saved, err := os.ReadFile(part.FilePath); err != nil || !bytes.Equal(saved, raw) {
			t.Fatalf("%s: original not saved: %v", tc.name, err)
		}
	}
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := StoreAudioPart(ctx, "late.mp3", "audio/mpeg", []byte("ID3")); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled upload = %v", err)
	}
	if entries, _ := os.ReadDir(Dir()); len(entries) != 0 {
		t.Fatalf("canceled upload left %d stored originals", len(entries))
	}
}
