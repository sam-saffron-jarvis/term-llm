package cmd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestMusicGeminiAccountAlias(t *testing.T) {
	var gotModel, gotInput string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/paid/v1beta/interactions" || r.Header.Get("x-goog-api-key") != "test-paid-key" {
			t.Error("Lyria request did not use the configured alias endpoint and key")
		}
		var body struct{ Model, Input string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		gotModel, gotInput = body.Model, body.Input
		fmt.Fprint(w, `{"status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"Lyrics"},{"type":"audio","data":"SUQz","mime_type":"audio/mpeg"}]}]}`)
	}))
	defer srv.Close()
	writeMusicGeminiConfig(t, srv.URL)

	t.Run("provider:model with raw output", func(t *testing.T) {
		resetMediaFlags(t, musicCmd)
		out, stderr, err := runMediaCommand(t, musicCmd, "-p", "gemini-paid:lyria-3-clip-preview", "-o", "-", "piano riff")
		if err != nil || out != "ID3" || stderr != "" || gotModel != "lyria-3-clip-preview" || gotInput != "piano riff" {
			t.Fatalf("out=%q stderr=%q model=%q prompt=%q err=%v", out, stderr, gotModel, gotInput, err)
		}
	})

	t.Run("explicit model wins and results identify selected account", func(t *testing.T) {
		resetMediaFlags(t, musicCmd)
		path := filepath.Join(t.TempDir(), "song.mp3")
		out, _, err := runMediaCommand(t, musicCmd, "-p", "gemini-paid:lyria-3-clip-preview", "--model", "lyria-3-pro-preview", "--force-instrumental", "--json", "-o", path, "piano riff")
		must.NoErr(t, err)
		var result musicJSONResult
		must.NoErr(t, json.Unmarshal([]byte(out), &result))
		var metadata struct{ Text []string }
		must.NoErr(t, json.Unmarshal(result.Metadata, &metadata))
		if result.Provider != "gemini-paid" || result.Model != "lyria-3-pro-preview" || result.Model != gotModel || !strings.Contains(gotInput, "Instrumental only, no vocals.") || result.Output == nil || result.Output.Path != path || !slices.Equal(metadata.Text, []string{"Lyrics"}) {
			t.Fatalf("unexpected output: %s (prompt %q)", out, gotInput)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "ID3" {
			t.Fatalf("unexpected saved output %q: %v", data, err)
		}
	})

	t.Run("bare alias defaults to Lyria Clip instead of its chat model", func(t *testing.T) {
		resetMediaFlags(t, musicCmd)
		_, _, err := runMediaCommand(t, musicCmd, "-p", "gemini-paid", "-o", "-", "piano riff")
		if err != nil || gotModel != "lyria-3-clip-preview" {
			t.Fatalf("model=%q err=%v", gotModel, err)
		}
	})

	t.Run("mismatched format does not write output", func(t *testing.T) {
		resetMediaFlags(t, musicCmd)
		path := filepath.Join(t.TempDir(), "song.wav")
		_, _, err := runMediaCommand(t, musicCmd, "-p", "gemini-paid:lyria-3.5", "--format", "wav", "-o", path, "piano riff")
		if err == nil || !strings.Contains(err.Error(), "returned mp3 audio instead of requested wav") {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("mismatched response did not leave output absent: %v", err)
		}
	})

	t.Run("alias completion", func(t *testing.T) {
		resetMediaFlags(t, musicCmd)
		models, _ := musicProviderCompletion(musicCmd, nil, "gemini-paid:lyria-3.")
		if !slices.Equal(models, []string{"gemini-paid:lyria-3.5"}) {
			t.Fatalf("unexpected model completion: %v", models)
		}
		must.NoErr(t, musicCmd.Flags().Set("provider", "gemini-paid:lyria-3.5"))
		formats, _ := musicFormatCompletion(musicCmd, nil, "")
		if !slices.Equal(formats, []string{"mp3", "wav"}) {
			t.Fatalf("unexpected format completion: %v", formats)
		}
	})

	t.Run("alias must not fall back to the ambient key", func(t *testing.T) {
		resetMediaFlags(t, musicCmd)
		t.Setenv("TEST_MUSIC_GEMINI_PAID_KEY", "")
		_, _, err := runMediaCommand(t, musicCmd, "-p", "gemini-paid:lyria-3.5", "piano riff")
		if err == nil || !strings.Contains(err.Error(), "providers.gemini-paid.api_key") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func writeMusicGeminiConfig(t *testing.T, root string) {
	t.Helper()
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("GEMINI_API_KEY", "test-unrelated-key")
	t.Setenv("TEST_MUSIC_GEMINI_PAID_KEY", "test-paid-key")
	path := filepath.Join(configHome, "term-llm", "config.yaml")
	must.NoErr(t, os.MkdirAll(filepath.Dir(path), 0700))
	cfg := fmt.Sprintf(`default_provider: gemini
providers:
  gemini:
    base_url: http://127.0.0.1:1/not-used
  gemini-paid:
    type: gemini
    api_key: $TEST_MUSIC_GEMINI_PAID_KEY
    base_url: %s/paid/v1beta/
    model: gemini-3.8-flash
`, root)
	must.NoErr(t, os.WriteFile(path, []byte(cfg), 0600))
}
