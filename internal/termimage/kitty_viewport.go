package termimage

import (
	"crypto/sha256"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"sync"
)

func renderDirectKitty(req Request, cellW, cellH int, key string) (Result, error) {
	f, err := os.Open(req.Path)
	if err != nil {
		return Result{}, fmt.Errorf("load image: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Result{}, err
	}
	cols, rows, err := fitImageHeader(f, req, cellW, cellH)
	if err != nil {
		return Result{}, err
	}

	// Two window sizes may produce identical pixels. Share just the lossless
	// raster across generations, never Kitty IDs or placement state.
	dir, err := kittyTempPNGDir()
	if err != nil {
		return Result{}, err
	}
	source, err := filepath.Abs(req.Path)
	if err != nil {
		return Result{}, err
	}
	width, height := cols*cellW, rows*cellH
	identity := fmt.Sprintf("%s\x00%d\x00%d\x00%dx%d", source, info.Size(), info.ModTime().UnixNano(), width, height)
	path := filepath.Join(dir, fmt.Sprintf("vp-%x.png", sha256.Sum256([]byte(identity))))
	if !isCompleteKittyPNG(path, width, height) {
		img, gen := req.SourceCache.get(source, info)
		if img == nil {
			if _, err = f.Seek(0, 0); err != nil {
				return Result{}, err
			}
			img, _, err = image.Decode(f)
			if err != nil {
				return Result{}, fmt.Errorf("load image: %w", err)
			}
			req.SourceCache.put(gen, source, info, img)
		}
		scaled := scaledForCells(img, cols, rows, cellW, cellH)
		if err := writeKittyPNGAtomically(dir, path, scaled, png.BestSpeed); err != nil {
			return Result{}, fmt.Errorf("write Kitty temp PNG: %w", err)
		}
	}
	result := renderKittyDirectFile(path, cols, rows, key)
	result.CellHeightPx = cellH
	return result, nil
}

// Reject missing, truncated or wrong-sized files without decoding the raster.
func isCompleteKittyPNG(path string, wantW, wantH int) bool {
	const end = "\x00\x00\x00\x00IEND\xae\x42\x60\x82"
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < int64(len(end)) {
		return false
	}
	cfg, err := png.DecodeConfig(f)
	if err != nil || cfg.Width != wantW || cfg.Height != wantH {
		return false
	}
	var tail [len(end)]byte
	if _, err := f.ReadAt(tail[:], info.Size()-int64(len(tail))); err != nil {
		return false
	}
	return string(tail[:]) == end
}

const maxSourceCacheBytes = 8 << 20

// SourceCache retains at most one decoded source image (<=8 MiB pixel buffer)
// so changing fitted pixel sizes avoids re-decoding the same file.
type SourceCache struct {
	mu   sync.Mutex
	gen  uint64
	path string
	info os.FileInfo
	img  image.Image
}

// Clear drops any retained decoded image.
func (c *SourceCache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.gen++
	c.path, c.info, c.img = "", nil, nil
	c.mu.Unlock()
}

func (c *SourceCache) get(path string, info os.FileInfo) (image.Image, uint64) {
	if c == nil || info == nil {
		return nil, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.img != nil && c.path == path && c.info.Size() == info.Size() && c.info.ModTime().Equal(info.ModTime()) && os.SameFile(c.info, info) {
		return c.img, c.gen
	}
	return nil, c.gen
}

func (c *SourceCache) put(gen uint64, path string, info os.FileInfo, img image.Image) {
	if c == nil || info == nil {
		return
	}
	n, ok := sourcePixelBytes(img)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		return
	}
	if !ok || n <= 0 || n > maxSourceCacheBytes {
		if c.path == path {
			c.path, c.info, c.img = "", nil, nil
		}
		return
	}
	c.path, c.info, c.img = path, info, img
}

func sourcePixelBytes(img image.Image) (int64, bool) {
	switch im := img.(type) {
	case *image.RGBA:
		return int64(cap(im.Pix)), true
	case *image.NRGBA:
		return int64(cap(im.Pix)), true
	case *image.RGBA64:
		return int64(cap(im.Pix)), true
	case *image.NRGBA64:
		return int64(cap(im.Pix)), true
	case *image.Gray:
		return int64(cap(im.Pix)), true
	case *image.Gray16:
		return int64(cap(im.Pix)), true
	case *image.Alpha:
		return int64(cap(im.Pix)), true
	case *image.Alpha16:
		return int64(cap(im.Pix)), true
	case *image.Paletted:
		return int64(cap(im.Pix)), true
	case *image.CMYK:
		return int64(cap(im.Pix)), true
	case *image.YCbCr:
		return int64(cap(im.Y)) + int64(cap(im.Cb)) + int64(cap(im.Cr)), true
	case *image.NYCbCrA:
		return int64(cap(im.Y)) + int64(cap(im.Cb)) + int64(cap(im.Cr)) + int64(cap(im.A)), true
	default:
		return 0, false
	}
}
