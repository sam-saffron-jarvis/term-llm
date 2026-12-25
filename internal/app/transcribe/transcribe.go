// Package transcribe implements the transcribe command's application logic.
package transcribe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/mediautil"
	"github.com/term-llm/term-llm/internal/procutil"
)

// Options holds the transcribe command's flag values.
type Options struct {
	Language   string
	Porcelain  bool
	Provider   string
	Model      string
	Timestamps bool
}

// WhisperRunner runs the whisper binary and returns stdout, stderr and
// whether either stream was truncated.
type WhisperRunner func(ctx context.Context, bin string, args []string) (stdout, stderr string, truncated bool, err error)

// Truncator trims implausibly long transcripts.
type Truncator func(ctx context.Context, filePath, transcript string) string

// WhisperCLI carries the whisper-cli dependencies.
type WhisperCLI struct {
	OutputLimit int64
	WaitDelay   time.Duration
	Runner      WhisperRunner
	Truncator   Truncator
}

// NewWhisperCLI returns production defaults.
func NewWhisperCLI() *WhisperCLI {
	w := &WhisperCLI{
		OutputLimit: 1 << 20,
		WaitDelay:   time.Second,
		Truncator:   llm.TruncateTranscriptIfImplausible,
	}
	w.Runner = w.run
	return w
}

// Run transcribes filePath using whisper.cpp's whisper-cli. modelPath may be
// empty to use WHISPER_MODEL, the local_whisper provider or a default location.
func (w *WhisperCLI) Run(ctx context.Context, cfg *config.Config, filePath, language, modelPath string) (string, error) {
	whisperBin, err := exec.LookPath("whisper-cli")
	if err != nil {
		return "", fmt.Errorf("whisper-cli not found in PATH (install whisper.cpp)")
	}

	if modelPath == "" {
		modelPath = os.Getenv("WHISPER_MODEL")
	}
	if modelPath == "" {
		modelPath = cfg.Providers["local_whisper"].Model
	}
	if modelPath == "" {
		home, _ := os.UserHomeDir()
		candidates := []string{
			filepath.Join(home, ".local/share/whisper/models/ggml-base.bin"),
			filepath.Join(home, ".local/share/whisper/models/ggml-small.bin"),
			"/usr/share/whisper/models/ggml-base.bin",
			"/usr/local/share/whisper/models/ggml-base.bin",
		}
		for _, candidate := range candidates {
			if _, err := os.Stat(candidate); err == nil {
				modelPath = candidate
				break
			}
		}
	}
	if modelPath == "" {
		return "", fmt.Errorf("no whisper model found; use --model, WHISPER_MODEL or providers.local_whisper.model")
	}
	modelPath = mediautil.ExpandPath(modelPath)
	if _, err := os.Stat(modelPath); err != nil {
		return "", fmt.Errorf("whisper model: %w", err)
	}

	if language == "" {
		language = "auto" // whisper.cpp assumes English otherwise.
	}
	args := []string{"-m", modelPath, "-f", filePath, "-l", language, "-np"}

	stdout, stderr, truncated, err := w.Runner(ctx, whisperBin, args)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "", fmt.Errorf("whisper-cli: %w", context.DeadlineExceeded)
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return "", fmt.Errorf("whisper-cli: %w", context.Canceled)
	}
	if truncated {
		return "", fmt.Errorf("whisper-cli: output exceeded %d bytes", w.OutputLimit)
	}
	// Some releases exit 0 after rejecting the language or failing to read the file.
	if err != nil || strings.TrimSpace(stdout) == "" {
		if msg := whisperError(stderr); msg != "" {
			return "", fmt.Errorf("whisper-cli: %s", msg)
		}
	}
	if err != nil {
		if msg := strings.TrimSpace(stderr); msg != "" {
			return "", fmt.Errorf("whisper-cli: %w: %s", err, msg)
		}
		return "", fmt.Errorf("whisper-cli: %w", err)
	}
	if cfg.Transcription.Timestamps {
		return strings.TrimSpace(stdout), nil
	}

	re := regexp.MustCompile(`^\[[\d:.,\s>-]+\]\s*`)
	var lines []string
	for _, line := range strings.Split(stdout, "\n") {
		line = re.ReplaceAllString(strings.TrimSpace(line), "")
		if line != "" {
			lines = append(lines, line)
		}
	}
	return w.Truncator(ctx, filePath, strings.Join(lines, " ")), nil
}

// whisperError returns whisper.cpp's first "error:" line. The rest of its stderr
// is decoder progress and, after a bad argument, the whole usage text.
func whisperError(stderr string) string {
	for line := range strings.Lines(stderr) {
		if msg, ok := strings.CutPrefix(line, "error:"); ok {
			return strings.TrimSpace(msg)
		}
	}
	return ""
}

func (w *WhisperCLI) run(ctx context.Context, whisperBin string, args []string) (string, string, bool, error) {
	cmd := exec.CommandContext(ctx, whisperBin, args...)
	cmd.WaitDelay = w.WaitDelay
	owned, prepErr := procutil.PrepareCommand(cmd)
	if prepErr != nil {
		return "", "", false, fmt.Errorf("whisper-cli setup failed: %w", prepErr)
	}
	defer owned.Close()

	stdout := procutil.NewLimitedBuffer(w.OutputLimit)
	stderr := procutil.NewLimitedBuffer(w.OutputLimit)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := owned.Run()
	return stdout.String(), stderr.String(), stdout.Truncated() || stderr.Truncated(), err
}

// Run transcribes args' file and writes the transcript to out.
func Run(ctx context.Context, cfg *config.Config, opts Options, filePath string, out, errOut io.Writer) error {
	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("open audio file: %w", err)
	}
	defer f.Close()

	mimeType, err := DetectAudioMimeType(filePath)
	if err != nil {
		return err
	}

	if !opts.Porcelain {
		fmt.Fprintf(errOut, "Transcribing %s (%s)...\n", filepath.Base(filePath), mimeType)
	}

	transcript, err := Audio(ctx, cfg, opts, filePath, strings.TrimSpace(opts.Language))
	if err != nil {
		return err
	}

	fmt.Fprintln(out, transcript)
	return nil
}

// DetectAudioMimeType maps a file extension to an audio MIME type.
func DetectAudioMimeType(filePath string) (string, error) {
	ext := strings.ToLower(filepath.Ext(filePath))
	switch ext {
	case ".ogg":
		return "audio/ogg", nil
	case ".mp3":
		return "audio/mpeg", nil
	case ".wav":
		return "audio/wav", nil
	case ".m4a":
		return "audio/mp4", nil
	case ".flac":
		return "audio/flac", nil
	case ".mp4":
		return "audio/mp4", nil
	case ".webm":
		return "audio/webm", nil
	default:
		return "", fmt.Errorf("unsupported audio extension %q", ext)
	}
}

// Audio transcribes filePath via the configured provider, applying option overrides.
func Audio(ctx context.Context, cfg *config.Config, opts Options, filePath, language string) (string, error) {
	providerOverride := strings.TrimSpace(opts.Provider)
	model := strings.TrimSpace(opts.Model)
	if opts.Timestamps {
		cfg.Transcription.Timestamps = true
	}

	const whisperCLI = "whisper-cli"
	configured := cfg.Transcription.Provider == whisperCLI
	if providerOverride == whisperCLI || providerOverride == "" && configured {
		// transcription.model names another provider's model unless this one is configured.
		if model == "" && configured {
			model = cfg.Transcription.Model
		}
		return NewWhisperCLI().Run(ctx, cfg, filePath, language, model)
	}

	if model != "" {
		cfg.Transcription.Model = model
	}
	return llm.TranscribeWithConfig(ctx, cfg, filePath, language, providerOverride)
}
