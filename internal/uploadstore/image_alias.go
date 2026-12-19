package uploadstore

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/term-llm/term-llm/internal/codemode"
	"github.com/term-llm/term-llm/internal/llm/core"
)

// LooksLikeImageUpload identifies paths that require a confined upload read,
// including legacy aliases without image metadata. It grants no access: even a
// missing upload, a symlink, or a path from another data home must not fall
// back to an ordinary local-file read.
func LooksLikeImageUpload(path string) bool {
	path = strings.ToLower(strings.TrimSpace(path))
	const uploads = "/term-llm/uploads/"
	return strings.Contains("/"+filepath.ToSlash(path), uploads) ||
		strings.Contains("/"+filepath.ToSlash(filepath.Clean(path)), uploads)
}

// ToolImageAliases classifies display paths before any reads or deduplication.
// Code Mode's Images are upload aliases even when the same path also appears
// in Media. Independent generated artifacts keep their ordinary file access.
func ToolImageAliases(tool string, parts []core.ToolContentPart, images []string, matchInline bool) func(path string) (ordered, uploadOnly bool) {
	uploads := make(map[string]bool)
	var script bool
	switch tool {
	case codemode.LegacyToolName, codemode.ExecToolName, codemode.WaitToolName, codemode.CancelToolName:
		script = true
		for _, path := range images {
			uploads[filepath.Clean(strings.TrimSpace(path))] = true
		}
	}
	// Only deduplication of inline script emissions needs a digest. Never
	// open the file to identify an alias, even when the upload is missing.
	paths := make(map[string]bool)
	stems := make(map[string]bool)
	for _, part := range parts {
		if part.Type != core.ToolContentPartImageData {
			continue
		}
		if path := strings.TrimSpace(part.ImagePath); path != "" {
			paths[filepath.Clean(path)] = true
		}
		if !script || !matchInline {
			continue
		}
		if raw, ok := decodeImageData(part.ImageData); ok {
			sum := sha256.Sum256(raw)
			stems[fmt.Sprintf("uploaded_image_%x", sum[:16])] = true
		}
	}
	return func(path string) (ordered, uploadOnly bool) {
		clean := filepath.Clean(strings.TrimSpace(path))
		stem := strings.TrimSuffix(filepath.Base(clean), filepath.Ext(clean))
		ordered = paths[clean] || stems[stem]
		return ordered, ordered || uploads[clean] || LooksLikeImageUpload(path)
	}
}
