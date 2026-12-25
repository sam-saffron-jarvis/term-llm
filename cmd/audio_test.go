package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestResolveAudioTextFromArgs(t *testing.T) {
	text, err := resolveAudioText(&cobra.Command{}, []string{"hello", "world"})
	must.NoErr(t, err, "resolveAudioText")
	if text != "hello world" {
		t.Fatalf("text = %q, want hello world", text)
	}
}

func TestSaveAudioOutputCustomPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clip.mp3")
	got, err := saveAudioOutput(dir, "hello", path, "mp3", []byte("audio-bytes"))
	must.NoErr(t, err, "saveAudioOutput")
	if got != path {
		t.Fatalf("path = %q, want %q", got, path)
	}
	data, err := os.ReadFile(path)
	must.NoErr(t, err, "read output")
	if string(data) != "audio-bytes" {
		t.Fatalf("data = %q, want audio-bytes", string(data))
	}
}

func TestEmitAudioJSON(t *testing.T) {
	oldJSON := audioJSON
	audioJSON = true
	defer func() { audioJSON = oldJSON }()

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)

	must.NoErr(t, emitAudioJSON(cmd, audioJSONResult{
		Provider: "venice",
		Text:     "hello",
		Model:    "tts-kokoro",
		Voice:    "af_sky",
		Format:   "mp3",
		Output:   &audioJSONOutput{Path: "clip.mp3", MimeType: "audio/mpeg", Bytes: 5},
	}), "emitAudioJSON")
	var got map[string]any
	must.NoErr(t, json.Unmarshal(out.Bytes(), &got), "unmarshal")
	if got["provider"] != "venice" || got["voice"] != "af_sky" {
		t.Fatalf("unexpected json: %#v", got)
	}
}
