package termimage

import (
	"crypto/sha256"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
)

// Reserve rows from the header alone. A transcript can contain many images
// but only the ones intersecting the viewport need pixel data.
func renderDirectKitty(req Request, info os.FileInfo, cellW, cellH int, key string) (Result, error) {
	f, err := os.Open(req.Path)
	if err != nil {
		return Result{}, fmt.Errorf("load image: %w", err)
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return Result{}, fmt.Errorf("load image: %w", err)
	}
	cols, rows := fitBounds(image.Rect(0, 0, cfg.Width, cfg.Height), req, cellW, cellH)
	if req.Mode == ModeViewport {
		return Result{Protocol: ProtocolKitty, WidthCells: cols, HeightCells: rows}, nil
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
		if _, err = f.Seek(0, 0); err != nil {
			return Result{}, err
		}
		img, _, err := image.Decode(f)
		if err != nil {
			return Result{}, fmt.Errorf("load image: %w", err)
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
