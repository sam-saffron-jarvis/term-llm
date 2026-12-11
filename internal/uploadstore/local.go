package uploadstore

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// LocalAttachment is an explicitly approved local text or audio attachment.
type LocalAttachment struct {
	Path    string
	Name    string
	Content string
	Size    int64
	Audio   *core.Part `json:",omitempty"`
}

// ReadApprovedLocalAttachment is for explicit local paths after app approval.
// It is not used to resolve provider replay or remote user-controlled paths.
func ReadApprovedLocalAttachment(ctx context.Context, path string) (*LocalAttachment, error) {
	// Resolve path
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve path: %w", err)
	}

	info, err := os.Stat(absPath)
	if err != nil {
		return nil, fmt.Errorf("failed to stat file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("cannot attach non-regular file: %s", path)
	}

	// Check file size before reading
	if info.Size() > MaxAttachmentBytes {
		return nil, fmt.Errorf("file too large: %s (%.1fMB, max %.1fMB)",
			path, float64(info.Size())/(1<<20), float64(MaxAttachmentBytes)/(1<<20))
	}

	// Read file content
	content, err := readAttachment(absPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read file: %w", err)
	}

	attachment := &LocalAttachment{Path: absPath, Name: filepath.Base(absPath), Size: int64(len(content))}
	mediaType := NormalizeAudioMediaType(attachment.Name, http.DetectContentType(content), content)
	if core.AudioMediaType(mediaType) != "" {
		part, err := StoreAudioPart(ctx, attachment.Name, mediaType, content)
		if err != nil {
			return nil, err
		}
		attachment.Audio = &part
		return attachment, nil
	}
	// Other binary attachments still require their dedicated UI path.
	if bytes.IndexByte(content[:min(8192, len(content))], 0) >= 0 {
		return nil, fmt.Errorf("cannot attach binary file: %s", path)
	}
	attachment.Content = string(content)
	return attachment, nil
}

func readAttachment(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, MaxAttachmentBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxAttachmentBytes {
		return nil, ErrUploadTooLarge
	}
	return data, nil
}
