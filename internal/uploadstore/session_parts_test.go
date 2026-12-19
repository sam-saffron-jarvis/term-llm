package uploadstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestToolImageStorage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	const encoded = "aGVsbG8="
	image := &core.ToolImageData{Base64: encoded, MediaType: "image/jpeg", Width: 12, Height: 34, Detail: "high"}
	item := core.ToolContentPart{Type: core.ToolContentPartImageData, ImageData: image, TimestampSeconds: 1.5}
	parts := core.ToolResultMessageFromOutput("call", "inspect_media", core.ToolOutput{
		ContentParts: []core.ToolContentPart{item, {Type: core.ToolContentPartText, Text: "between"}, item},
	}, nil).Parts
	before, err := PartsJSONForStorage(parts, false)
	if err != nil || strings.Count(before, encoded) != 2 {
		t.Fatalf("default storage: %s, %v", before, err)
	}
	dir := filepath.Join(home, "term-llm", "uploads")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("unexpected uploads directory: %v", err)
	}
	stored, err := PartsJSONForStorage(parts, true)
	if err != nil || strings.Contains(stored, encoded) {
		t.Fatalf("stripped storage: %s, %v", stored, err)
	}
	after, err := PartsJSONForStorage(parts, false)
	if err != nil || after != before || image.Base64 != encoded {
		t.Fatalf("source mutated: %s, %v", after, err)
	}
	digest := sha256.Sum256([]byte("hello"))
	path := filepath.Join(dir, fmt.Sprintf("uploaded_image_%x.jpg", digest[:16]))
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "hello" {
		t.Fatalf("saved image: %q, %v", data, err)
	}
	var replay []core.Part
	if err := json.Unmarshal([]byte(stored), &replay); err != nil {
		t.Fatal(err)
	}
	if again, err := PartsJSONForStorage(replay, true); err != nil || again != stored {
		t.Fatalf("resaving stripped parts changed the transcript: %s, %v", again, err)
	}
	got := replay[0].ToolResult.ContentParts
	if len(got) != 3 || got[1].Text != "between" {
		t.Fatalf("order: %+v", got)
	}
	want := *image
	want.Base64 = ""
	for _, i := range []int{0, 2} {
		if got[i].ImageData == nil || *got[i].ImageData != want || got[i].TimestampSeconds != 1.5 || got[i].ImagePath != path {
			t.Fatalf("metadata: %s", stored)
		}
	}
}

func TestToolImageStorageFallback(t *testing.T) {
	for _, tc := range []struct {
		b64         string
		blockWrites bool
	}{
		{"invalid!", false},
		{"aGVs\r\nbG8=", false},
		{" aGVsbG8= ", false},
		{"aGVsbG9=", false}, // Nonzero padding bits also decode to "hello".
		{"  ", false},
		{"aGVsbG8=", true},
	} {
		home := t.TempDir()
		t.Setenv("XDG_DATA_HOME", home)
		if tc.blockWrites {
			if err := os.WriteFile(filepath.Join(home, "term-llm"), []byte("not a directory"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		parts := core.ToolResultMessageFromOutput("call", "view_image", core.ToolOutput{ContentParts: []core.ToolContentPart{
			{Type: core.ToolContentPartImageData, ImageData: &core.ToolImageData{Base64: tc.b64}},
		}}, nil).Parts
		want, err := PartsJSONForStorage(parts, false)
		if err != nil {
			t.Fatal(err)
		}
		got, err := PartsJSONForStorage(parts, true)
		if err != nil || got != want {
			t.Errorf("fallback %q: %s, %v", tc.b64, got, err)
		}
	}
}

func TestToolImageStorageExistingPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	dir := filepath.Join(home, "term-llm", "uploads")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "upload.png")
	outside := filepath.Join(home, "outside.png")
	for _, file := range []string{path, outside} {
		if err := os.WriteFile(file, []byte("hello"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mismatch := filepath.Join(dir, "mismatch.png")
	if err := os.WriteFile(mismatch, []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	const valid = "aGVsbG8="
	cases := []struct {
		path, encoded string
		strip         bool
	}{
		{path, valid, true},
		{path, "aGVs\r\nbG8=", false},
		{path, "invalid!", false},
		{outside, valid, false},
		{path + ".missing", valid, false},
		{mismatch, valid, false},
	}
	for _, tc := range cases {
		item := core.ToolContentPart{Type: core.ToolContentPartImageData, ImagePath: tc.path, ImageData: &core.ToolImageData{Base64: tc.encoded}}
		parts := core.ToolResultMessageFromOutput("call", "view_image", core.ToolOutput{ContentParts: []core.ToolContentPart{item}}, nil).Parts
		encodedJSON, err := json.Marshal(tc.encoded)
		if err != nil {
			t.Fatal(err)
		}
		got, err := PartsJSONForStorage(parts, true)
		if err != nil || strings.Contains(got, string(encodedJSON)) == tc.strip {
			t.Errorf("path %q strip=%v: %s (%v)", tc.path, tc.strip, got, err)
		}
	}
}

func requireRejectedImage(t *testing.T, path string) {
	t.Helper()
	if raw, ok := ReadUploadImage(path); ok || raw != nil {
		t.Errorf("ReadUploadImage(%q) returned %d bytes, ok=%t", path, len(raw), ok)
	}
	if n, ok := StatUploadImage(path); ok || n != 0 || IsUploadPath(path) {
		t.Errorf("accepted %q: size=%d, ok=%t", path, n, ok)
	}
}

func TestUploadImagePathBoundary(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	dir := filepath.Join(home, "term-llm", "uploads")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "frame.jpg")
	outside := filepath.Join(home, "secret.jpg")
	empty := filepath.Join(dir, "empty.jpg")
	large := filepath.Join(dir, "large.jpg")
	for file, data := range map[string]string{path: "frame", outside: "secret", empty: "", large: "x"} {
		if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if n, ok := StatUploadImage(path); !ok || n != 5 || !IsUploadPath(path) {
		t.Fatalf("stat = %d, %t", n, ok)
	}
	if data, ok := ReadUploadImage(path); !ok || string(data) != "frame" {
		t.Fatalf("read = %q, %t", data, ok)
	}
	if err := os.Truncate(large, MaxAttachmentBytes); err != nil {
		t.Fatal(err)
	}
	if n, ok := StatUploadImage(large); !ok || n != MaxAttachmentBytes {
		t.Fatalf("limit stat = %d, %t", n, ok)
	}
	if err := os.Truncate(large, MaxAttachmentBytes+1); err != nil {
		t.Fatal(err)
	}
	traversal := dir + filepath.FromSlash("/../uploads/frame.jpg")
	for _, bad := range []string{"", "frame.jpg", dir, outside, empty, large, traversal, path + ".gone"} {
		requireRejectedImage(t, bad)
	}
	for _, target := range []string{outside, filepath.Base(path)} {
		link := filepath.Join(dir, "link-"+filepath.Base(target))
		if os.Symlink(target, link) == nil {
			requireRejectedImage(t, link)
		}
	}
}

func TestUploadImageSymlinkedDataDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	dataDir := filepath.Join(home, "term-llm")
	if err := os.Symlink(t.TempDir(), dataDir); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	path, ok := SaveImageDataToUploads(&core.ToolImageData{Base64: "aGVsbG8="})
	if !ok || filepath.Dir(path) != filepath.Join(dataDir, "uploads") {
		t.Fatalf("save through symlinked data dir = %q, %t", path, ok)
	}
	if raw, ok := ReadUploadImage(path); !ok || string(raw) != "hello" {
		t.Fatalf("read through symlinked data dir = %q, %t", raw, ok)
	}
}

func TestUploadImageRejectsSymlinkDirectories(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	dir := filepath.Join(home, "term-llm", "uploads")
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), dir); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	path := filepath.Join(dir, "secret.png")
	if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	requireRejectedImage(t, path)
	if p, ok := SaveImageDataToUploads(&core.ToolImageData{Base64: "aGVsbG8="}); ok || p != "" {
		t.Fatalf("saved via symlink: %q", p)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected writes: %v, %v", entries, err)
	}
}

func TestUploadImageSwapAfterOpen(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	path, ok := SaveImageDataToUploads(&core.ToolImageData{Base64: "aGVsbG8="})
	if !ok {
		t.Fatal("save failed")
	}
	outside := filepath.Join(home, "secret.png")
	if err := os.WriteFile(outside, []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Force a swap precisely between validation and read, without racing a goroutine.
	f, info := openUploadImage(path)
	if f == nil {
		t.Fatal("open failed")
	}
	defer f.Close()
	if err := os.Rename(path, path+".old"); err != nil {
		t.Skipf("cannot rename open file: %v", err)
	}
	if err := os.Symlink(outside, path); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if raw, ok := readOpenedImage(f, info); !ok || string(raw) != "hello" {
		t.Fatalf("read after swap = %q, %t", raw, ok)
	}
	requireRejectedImage(t, path)
}

func TestToolImageStorageConcurrentPublication(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	dir := filepath.Join(home, "term-llm", "uploads")
	raw := bytes.Repeat([]byte("image"), 8192)
	image := &core.ToolImageData{Base64: base64.StdEncoding.EncodeToString(raw), MediaType: "image/webp"}
	parts := core.ToolResultMessageFromOutput("call", "view_image", core.ToolOutput{ContentParts: []core.ToolContentPart{
		{Type: core.ToolContentPartImageData, ImageData: image},
	}}, nil).Parts
	sum := sha256.Sum256(raw)
	want := filepath.Join(dir, fmt.Sprintf("uploaded_image_%x.webp", sum[:16]))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			<-start
			stored, err := PartsJSONForStorage(parts, true)
			if err != nil {
				t.Error(err)
				return
			}
			var replay []core.Part
			if err := json.Unmarshal([]byte(stored), &replay); err != nil {
				t.Error(err)
				return
			}
			if len(replay) != 1 || replay[0].ToolResult == nil || len(replay[0].ToolResult.ContentParts) != 1 {
				t.Errorf("missing tool image in replay")
				return
			}
			item := replay[0].ToolResult.ContentParts[0]
			if item.ImagePath != want || item.ImageData == nil || item.ImageData.Base64 != "" {
				t.Errorf("expected stripped image at %q, got path %q", want, item.ImagePath)
				return
			}
			if got, ok := ReadUploadImage(item.ImagePath); !ok || !bytes.Equal(got, raw) {
				t.Errorf("read incomplete image: %d bytes, ok=%t", len(got), ok)
			}
		})
	}
	close(start)
	wg.Wait()
	source := parts[0].ToolResult.ContentParts[0]
	if source.ImagePath != "" || source.ImageData.Base64 != base64.StdEncoding.EncodeToString(raw) {
		t.Fatal("concurrent storage mutated the in-memory tool result")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("expected one file and no staging residue: %v, %v", entries, err)
	}
	for path, perm := range map[string]os.FileMode{dir: 0o700, want: 0o600} {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != perm {
			t.Errorf("%q mode = %o, want %o", path, info.Mode().Perm(), perm)
		}
	}
}

func TestToolImageStorageDigestConflicts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	image := &core.ToolImageData{Base64: "aGVsbG8="}
	parts := core.ToolResultMessageFromOutput("call", "view_image", core.ToolOutput{ContentParts: []core.ToolContentPart{
		{Type: core.ToolContentPartImageData, ImageData: image},
	}}, nil).Parts
	inline, err := PartsJSONForStorage(parts, false)
	if err != nil {
		t.Fatal(err)
	}
	requireInline := func() {
		t.Helper()
		if got, err := PartsJSONForStorage(parts, true); err != nil || got != inline {
			t.Fatalf("lost inline fallback for digest conflict: %s, %v", got, err)
		}
	}
	path, ok := SaveImageDataToUploads(image)
	if !ok {
		t.Fatal("save failed")
	}
	for _, conflict := range []string{"", "he", "wrong"} {
		if err := os.WriteFile(path, []byte(conflict), 0o600); err != nil {
			t.Fatal(err)
		}
		requireInline()
		if got, err := os.ReadFile(path); err != nil || string(got) != conflict {
			t.Fatalf("overwrote conflict: %q, %v", got, err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(filepath.Dir(path), "other.png")
	if err := os.WriteFile(target, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(target), path); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	requireInline()
	if _, err := os.Readlink(path); err != nil {
		t.Fatalf("replaced symlink: %v", err)
	}
}

func TestUploadImageRejectsOversizeInline(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_DATA_HOME", home)
	// No padding: one byte over the decoded limit, despite the same encoded length.
	encoded := strings.Repeat("A", base64.StdEncoding.EncodedLen(MaxAttachmentBytes))
	if path, ok := SaveImageDataToUploads(&core.ToolImageData{Base64: encoded}); ok || path != "" {
		t.Fatalf("saved oversized image: %q", path)
	}
	if _, err := os.Stat(filepath.Join(home, "term-llm")); !os.IsNotExist(err) {
		t.Fatalf("oversized image touched storage: %v", err)
	}
}
