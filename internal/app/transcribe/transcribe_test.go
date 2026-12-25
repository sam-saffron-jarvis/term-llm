package transcribe

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// fakeWhisper puts a whisper-cli script on PATH and makes a new current
// directory holding sample.wav and model files, WHISPER_MODEL being env.bin.
func fakeWhisper(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"whisper-cli": "#!/bin/sh\n" + script + "\n",
		"sample.wav":  "fake-audio",
		"env.bin":     "",
		"config.bin":  "",
		"flag.bin":    "",
	} {
		must.NoErr(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755))
	}
	t.Chdir(dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WHISPER_MODEL", "env.bin")
}

func runTranscribe(opts Options, cfg config.TranscriptionConfig) (string, error) {
	var out strings.Builder
	err := Run(context.Background(), &config.Config{Transcription: cfg}, opts, "sample.wav", &out, io.Discard)
	return out.String(), err
}

func TestRunUsesWhisperCLI(t *testing.T) {
	const segments = "[00:00:00.000 --> 00:00:02.000]   Hello there.\n[00:00:02.000 --> 00:00:04.000]   How are you?\n"
	const plain = "Hello there. How are you?\n"
	for _, tt := range []struct {
		name     string
		opts     Options
		cfg      config.TranscriptionConfig
		wantArgs string
		want     string
	}{
		{"flag", Options{Provider: "whisper-cli"}, config.TranscriptionConfig{},
			"-m env.bin -f sample.wav -l auto -np", plain},
		{"flag over another provider's model", Options{Provider: "whisper-cli"}, config.TranscriptionConfig{Provider: "openai", Model: "whisper-1"},
			"-m env.bin -f sample.wav -l auto -np", plain},
		{"config", Options{}, config.TranscriptionConfig{Provider: "whisper-cli", Model: "config.bin"},
			"-m config.bin -f sample.wav -l auto -np", plain},
		{"model and language flags", Options{Model: "flag.bin", Language: "de"}, config.TranscriptionConfig{Provider: "whisper-cli", Model: "config.bin"},
			"-m flag.bin -f sample.wav -l de -np", plain},
		{"timestamps", Options{Provider: "whisper-cli", Timestamps: true}, config.TranscriptionConfig{},
			"-m env.bin -f sample.wav -l auto -np", segments},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fakeWhisper(t, `echo "$*" > args; printf '\n`+strings.ReplaceAll(segments, "\n", `\n`)+`'`)
			got, err := runTranscribe(tt.opts, tt.cfg)
			must.NoErr(t, err)
			if got != tt.want {
				t.Errorf("transcript = %q, want %q", got, tt.want)
			}
			args, err := os.ReadFile("args")
			must.NoErr(t, err)
			if strings.TrimSpace(string(args)) != tt.wantArgs {
				t.Errorf("whisper-cli arguments = %q, want %q", args, tt.wantArgs)
			}
		})
	}
}

func TestRunReportsWhisperCLIFailures(t *testing.T) {
	for _, tt := range []struct{ name, script, model, path, want string }{
		{name: "error with exit status 0", script: `printf "error: unknown language 'xx'\n\nusage: whisper-cli\n" >&2`, want: "whisper-cli: unknown language 'xx'"},
		{name: "crash", script: `echo "reading audio" >&2; exit 3`, want: "whisper-cli: exit status 3: reading audio"},
		{name: "missing model", script: ":", model: "nope.bin", want: "whisper model: stat nope.bin: no such file or directory"},
		{name: "missing program", script: ":", path: "/nonexistent", want: "whisper-cli not found in PATH (install whisper.cpp)"},
		{name: "silence is not a failure", script: ":"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fakeWhisper(t, tt.script)
			if tt.path != "" {
				t.Setenv("PATH", tt.path)
			}
			_, err := runTranscribe(Options{Provider: "whisper-cli", Model: tt.model}, config.TranscriptionConfig{})
			if got := errText(err); got != tt.want {
				t.Fatalf("error = %q, want %q", got, tt.want)
			}
		})
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestTranscribeWhisperCLI_RejectsOversizedOutput(t *testing.T) {
	w := NewWhisperCLI()
	w.Runner = func(context.Context, string, []string) (string, string, bool, error) {
		return "", "", true, nil
	}

	fakeWhisper(t, ":")

	_, err := w.Run(context.Background(), &config.Config{}, "sample.wav", "", "")
	if err == nil {
		t.Fatalf("expected transcribeWhisperCLI to fail")
	}
	if !strings.Contains(err.Error(), "output exceeded") {
		t.Fatalf("error = %q, want contains %q", err.Error(), "output exceeded")
	}
}

func TestTranscribeWhisperCLI_TruncatesImplausiblyLongTranscript(t *testing.T) {
	// Generate a 400-word output (exceeds 350 WPM for 1 minute)
	words := strings.TrimSpace(strings.Repeat("alpha ", 400))
	fakeWhisper(t, ":")

	w := NewWhisperCLI()
	w.Runner = func(context.Context, string, []string) (string, string, bool, error) {
		return words, "", false, nil
	}
	// Inject a truncator that uses a 1-minute duration bound
	w.Truncator = func(_ context.Context, _ string, transcript string) string {
		return llm.TruncateTranscriptForDuration(time.Minute, transcript)
	}

	result, err := w.Run(context.Background(), &config.Config{}, "sample.wav", "", "")
	must.NoErr(t, err)
	wordCount := len(strings.Fields(result))
	if wordCount != 350 {
		t.Fatalf("word count = %d, want 350 (truncated from 400)", wordCount)
	}
}

func TestTranscribeWhisperCLI_TimeoutKillsBackgroundChildrenPromptly(t *testing.T) {
	w := NewWhisperCLI()
	fakeWhisper(t, `sleep 1 & wait`)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := w.Run(ctx, &config.Config{}, "sample.wav", "", "")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected transcribeWhisperCLI to fail on timeout")
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("transcribeWhisperCLI took %v after timeout, want < 600ms", elapsed)
	}
}
