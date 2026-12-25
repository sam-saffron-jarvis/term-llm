package image

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/clipboard"
	"github.com/term-llm/term-llm/internal/pathutil"
	"github.com/term-llm/term-llm/internal/termimage"
)

// SaveImage saves image data to the configured output directory
// Returns the path where the image was saved
func SaveImage(data []byte, outputDir, prompt string) (string, error) {
	dir := ExpandPath(outputDir)

	// Ensure directory exists
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("failed to create output directory: %w", err)
	}

	ext := ".png"
	if http.DetectContentType(data) == "image/gif" {
		ext = ".gif"
	}
	return saveImageFile(data, dir, generateFilename(prompt, ext))
}

// saveImageFile exclusively creates filename or the next available suffixed name.
func saveImageFile(data []byte, dir, filename string) (string, error) {
	ext := filepath.Ext(filename)
	stem := strings.TrimSuffix(filename, ext)

	for suffix := 0; ; suffix++ {
		candidate := filename
		if suffix > 0 {
			candidate = fmt.Sprintf("%s-%d%s", stem, suffix+1, ext)
		}
		path := filepath.Join(dir, candidate)

		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("failed to create image: %w", err)
		}

		n, writeErr := file.Write(data)
		if writeErr == nil && n != len(data) {
			writeErr = io.ErrShortWrite
		}
		if writeErr != nil {
			_ = file.Close()
			_ = os.Remove(path)
			return "", fmt.Errorf("failed to write image: %w", writeErr)
		}
		if err := file.Close(); err != nil {
			_ = os.Remove(path)
			return "", fmt.Errorf("failed to close image: %w", err)
		}

		return path, nil
	}
}

// Display preserves animations on capable terminals. Other protocols retain
// their existing static preview (or no output for text-only terminals).
func (r *ImageResult) Display(imagePath string) error {
	if r.animation != nil {
		protocol := termimage.Select(termimage.Request{Mode: termimage.ModeOneShot}, termimage.DefaultEnvironment()).Protocol
		if protocol == termimage.ProtocolITerm || protocol == termimage.ProtocolKitty {
			return termimage.WriteGIF(os.Stdout, protocol, r.Data, r.animation)
		}
	}
	return DisplayImage(imagePath)
}

// DisplayImage displays the image in terminal using the shared termimage renderer.
// Returns nil if terminal doesn't support images (graceful degradation)
func DisplayImage(imagePath string) error {
	cap := DetectCapability()
	if cap == CapNone {
		return nil // graceful degradation
	}
	return RenderImageToWriter(os.Stdout, imagePath)
}

// CopyToClipboard copies image to clipboard (platform-aware)
// Attempts to copy actual image data, not just the path
func CopyToClipboard(imagePath string, imageData []byte) error {
	return clipboard.CopyImage(imagePath, imageData)
}

// ReadFromClipboard reads image data from the system clipboard
// Returns the image data and an error if clipboard doesn't contain an image
func ReadFromClipboard() ([]byte, error) {
	return clipboard.ReadImage()
}

// ExpandPath expands ~ and ~username to the appropriate home directory.
// It delegates to pathutil.Expand and returns the original path on error.
// Deprecated: prefer pathutil.Expand or pathutil.MustExpand directly.
func ExpandPath(path string) string {
	return pathutil.MustExpand(path)
}

// generateFilename creates a filename from timestamp and sanitized prompt
func generateFilename(prompt, ext string) string {
	timestamp := time.Now().Format("20060102-150405")
	safe := sanitizeForFilename(prompt)
	if len(safe) > 30 {
		safe = safe[:30]
	}
	if safe == "" {
		safe = "image"
	}
	return fmt.Sprintf("%s-%s%s", timestamp, safe, ext)
}

// sanitizeForFilename removes/replaces characters unsafe for filenames
func sanitizeForFilename(s string) string {
	// Replace spaces with underscores
	s = strings.ReplaceAll(s, " ", "_")
	// Remove non-alphanumeric except underscore and hyphen
	reg := regexp.MustCompile(`[^a-zA-Z0-9_-]`)
	s = reg.ReplaceAllString(s, "")
	// Collapse multiple underscores
	reg = regexp.MustCompile(`_+`)
	s = reg.ReplaceAllString(s, "_")
	// Trim leading/trailing underscores
	s = strings.Trim(s, "_")
	return strings.ToLower(s)
}
