package uploadstore

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"os"
	"path/filepath"
	"strings"

	"github.com/term-llm/term-llm/internal/appdata"
	"github.com/term-llm/term-llm/internal/fileprivacy"
	"github.com/term-llm/term-llm/internal/llm/core"
)

// The configured data directory may itself be a symlink. Pin it first, then
// require uploads to be a real directory beneath it.
func imageUploadRoot(create bool) (*os.Root, error) {
	dir, err := appdata.GetDataDir()
	if err != nil {
		return nil, err
	}
	if create {
		if err := fileprivacy.MkdirAll(dir); err != nil {
			return nil, err
		}
	}
	parent, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	const name = "uploads"
	if create {
		if err := parent.Mkdir(name, fileprivacy.DirMode); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	info, err := parent.Lstat(name)
	if err != nil || !info.IsDir() {
		return nil, ErrInvalidUpload
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, ErrInvalidUpload
	}
	return root, nil
}

func decodeImageData(data *core.ToolImageData) ([]byte, bool) {
	if data == nil {
		return nil, false
	}
	return decodeImageBase64(strings.TrimSpace(data.Base64), base64.StdEncoding)
}

func decodeImageBase64(encoded string, enc *base64.Encoding) ([]byte, bool) {
	if len(encoded) == 0 || len(encoded) > enc.EncodedLen(MaxAttachmentBytes) {
		return nil, false
	}
	raw, err := enc.DecodeString(encoded)
	if err != nil || len(raw) == 0 || len(raw) > MaxAttachmentBytes {
		return nil, false
	}
	return raw, true
}

// SaveImageDataToUploads materializes an inline image under its content digest.
// Callers must keep the original bytes if storage fails.
func SaveImageDataToUploads(imageData *core.ToolImageData) (string, bool) {
	return EnsureToolImageUploadPath("", imageData)
}

// EnsureToolImageUploadPath returns path when it already points to a matching
// private upload, otherwise materializes imageData under its content digest.
func EnsureToolImageUploadPath(path string, imageData *core.ToolImageData) (string, bool) {
	raw, ok := decodeImageData(imageData)
	if !ok {
		return "", false
	}
	if path = strings.TrimSpace(path); path != "" {
		if matched, ok := verifiedImagePath(path, imageData.MediaType, raw); ok {
			return matched, true
		}
	}
	return verifiedImagePath("", imageData.MediaType, raw)
}

// verifiedImagePath only publishes a new upload when no path was supplied.
// Verify the file (including a concurrent winner) under the same pinned root.
func verifiedImagePath(path, mediaType string, raw []byte) (string, bool) {
	root, err := imageUploadRoot(path == "")
	if err != nil {
		return "", false
	}
	defer root.Close()
	var name string
	if path == "" {
		sum := sha256.Sum256(raw)
		name = fmt.Sprintf("uploaded_image_%x%s", sum[:16], imageExtensionForMediaType(mediaType))
		if _, err := root.Lstat(name); errors.Is(err, os.ErrNotExist) {
			if err := publishImage(root, name, raw); err != nil {
				return "", false
			}
		} else if err != nil {
			return "", false
		}
		path = filepath.Join(root.Name(), name)
	} else {
		name = uploadImageName(root, path)
	}
	if !uploadImageMatches(root, name, raw) {
		return "", false
	}
	return path, true
}

const imageStagePrefix = ".stage-image-"

func publishImage(root *os.Root, name string, raw []byte) error {
	stage := imageStagePrefix + rand.Text()
	f, err := root.OpenFile(stage, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fileprivacy.FileMode)
	if err != nil {
		return err
	}
	defer root.Remove(stage)
	_, writeErr := f.Write(raw)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return err
	}
	// Unlike rename, Link cannot overwrite a file or symlink that appeared
	// while we were staging. Only complete files become visible at name.
	if err := root.Link(stage, name); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return syncDirectories(root, ".")
}

func imageExtensionForMediaType(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	default:
		return ".png"
	}
}

// openUploadImage accepts only direct children, as written by the upload
// store. Never reopen the caller's path after validating it.
func openUploadImage(path string) (*os.File, os.FileInfo) {
	root, err := imageUploadRoot(false)
	if err != nil {
		return nil, nil
	}
	defer root.Close()
	return openUploadImageAt(root, uploadImageName(root, strings.TrimSpace(path)))
}

func uploadImageName(root *os.Root, path string) string {
	name := filepath.Base(path)
	if path != filepath.Join(root.Name(), name) {
		return ""
	}
	return name
}

func openUploadImageAt(root *os.Root, name string) (*os.File, os.FileInfo) {
	if !filepath.IsLocal(name) || name == "." || strings.HasPrefix(name, imageStagePrefix) {
		return nil, nil
	}
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > MaxAttachmentBytes {
		return nil, nil
	}
	f, err := root.OpenFile(name, imageReadFlags, 0)
	if err != nil {
		return nil, nil
	}
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) || opened.Size() != info.Size() {
		f.Close()
		return nil, nil
	}
	return f, opened
}

func readOpenedImage(f *os.File, info os.FileInfo) ([]byte, bool) {
	raw := make([]byte, info.Size())
	if _, err := io.ReadFull(f, raw); err != nil {
		return nil, false
	}
	after, err := f.Stat()
	if err != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return nil, false
	}
	return raw, true
}

// Only drop inline tool bytes for an exact, private copy. Check size before
// reading so a small image cannot force a full read of a large upload.
func uploadImageMatches(root *os.Root, name string, raw []byte) bool {
	f, info := openUploadImageAt(root, name)
	if f == nil {
		return false
	}
	defer f.Close()
	if info.Size() != int64(len(raw)) || fileprivacy.CheckFile(info) != nil {
		return false
	}
	stored, ok := readOpenedImage(f, info)
	return ok && bytes.Equal(stored, raw)
}

// ReadUploadImage reads a nonempty, bounded image from the verified descriptor.
func ReadUploadImage(path string) ([]byte, bool) {
	f, info := openUploadImage(path)
	if f == nil {
		return nil, false
	}
	defer f.Close()
	return readOpenedImage(f, info)
}

// StatUploadImage returns the size of an openable stored image without reading
// its bytes. Call ReadUploadImage, not os.ReadFile, to obtain the content.
func StatUploadImage(path string) (int64, bool) {
	f, info := openUploadImage(path)
	if f == nil {
		return 0, false
	}
	f.Close()
	return info.Size(), true
}

// IsUploadPath reports whether path is a readable, bounded upload image.
func IsUploadPath(path string) bool {
	_, ok := StatUploadImage(path)
	return ok
}

// HydrateImage restores an upload for a provider or for presentation, copying
// metadata rather than mutating the persisted part.
func HydrateImage(path string, metadata *core.ToolImageData) *core.ToolImageData {
	image, _ := hydrateImage(path, metadata, math.MaxInt)
	return image
}

// ResolveToolImage prefers inline bytes. A nil image means a read failure
// unless overBudget is true; oversized uploads are never read into memory.
func ResolveToolImage(item core.ToolContentPart, maxBytes int) (image *core.ToolImageData, overBudget bool) {
	if !hasImageBytes(item.ImageData) {
		return hydrateImage(item.ImagePath, item.ImageData, maxBytes)
	}
	if len(item.ImageData.Base64) > maxBytes {
		return nil, true
	}
	return item.ImageData, false
}

func hydrateImage(path string, metadata *core.ToolImageData, maxBytes int) (*core.ToolImageData, bool) {
	f, info := openUploadImage(path)
	if f == nil {
		return nil, false
	}
	defer f.Close()
	if base64.StdEncoding.EncodedLen(int(info.Size())) > maxBytes {
		return nil, true
	}
	data, ok := readOpenedImage(f, info)
	if !ok {
		return nil, false
	}
	var image core.ToolImageData
	if metadata != nil {
		image = *metadata
		image.MediaType = strings.TrimSpace(image.MediaType)
	}
	if image.MediaType == "" {
		image.MediaType = mime.TypeByExtension(strings.ToLower(filepath.Ext(strings.TrimSpace(path))))
	}
	if image.MediaType == "" {
		image.MediaType = "image/png"
	}
	image.Base64 = base64.StdEncoding.EncodeToString(data)
	return &image, false
}

// ToolImagePart adapts ordered images for display. Pass the confined bytes,
// never a validated path for a less restricted serving layer to reopen.
func ToolImagePart(item core.ToolContentPart) core.Part {
	image, _ := ResolveToolImage(item, math.MaxInt)
	return core.Part{Type: core.PartImage, ImageData: image}
}

// AppendToolMedia preserves upload provenance when a share discards the
// producing tool result. Referenced image artifacts backed by Code Mode upload
// aliases outside uploads/ lose their local paths so exports cannot fall back
// to ordinary local-file reads.
func AppendToolMedia(out []core.MediaArtifact, result *core.ToolResult) []core.MediaArtifact {
	if result == nil || len(result.Media) == 0 {
		return out
	}
	alias := ToolImageAliases(result.Name, result.ContentParts, result.Images, false)
	for _, item := range result.Media {
		if _, uploadOnly := alias(item.Path()); uploadOnly && !LooksLikeImageUpload(item.Path()) {
			item.StoredPath = ""
			item.SourcePath = ""
		}
		out = append(out, item)
	}
	return out
}
