package termimage

import (
	"fmt"
	stdimage "image"
	"image/color"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/image/draw"
)

// RenderViewportANSI renders an ANSI half-block preview for previously reserved
// exact cell dimensions without refitting. Results reuse the bounded render
// cache keyed on source path, size, modification time, effective dimensions,
// and normalized background color.
func RenderViewportANSI(path string, cols, rows int, background color.Color) (Result, error) {
	path = strings.TrimSpace(path)
	if cols < 1 || rows < 1 {
		return Result{Protocol: ProtocolANSI, TextFallback: path}, fmt.Errorf("invalid ANSI viewport dimensions: %dx%d", cols, rows)
	}

	info, err := os.Stat(path)
	if err != nil {
		return Result{Protocol: ProtocolANSI, TextFallback: path}, fmt.Errorf("stat image: %w", err)
	}

	source, err := filepath.Abs(path)
	if err != nil {
		return Result{}, err
	}
	bg := normalizeBackground(background)
	key := fmt.Sprintf("viewport-ansi\x00%s\x00%d\x00%d\x00%dx%d\x00%d,%d,%d,%d", source, info.Size(), info.ModTime().UnixNano(), cols, rows, bg.R, bg.G, bg.B, bg.A)
	if cached, ok := getCached(key); ok {
		cached.TextFallback = path
		return cached, nil
	}

	img, err := loadImage(path)
	if err != nil {
		return Result{Protocol: ProtocolANSI, TextFallback: path, CacheKey: key}, fmt.Errorf("load image: %w", err)
	}

	result := renderANSICells(img, cols, rows, bg, key)
	result.TextFallback = path
	putCached(key, result)
	return result, nil
}

func renderANSI(img stdimage.Image, req Request, cellW, cellH int, cacheKey string) (Result, error) {
	cols, rows := fitCells(img, req, cellW, cellH)
	if cols < 1 {
		cols = 1
	}
	if rows < 1 {
		rows = 1
	}
	return renderANSICells(img, cols, rows, normalizeBackground(req.Background), cacheKey), nil
}

func renderANSICells(img stdimage.Image, cols, rows int, bg color.NRGBA, cacheKey string) Result {
	// One terminal row is represented by an upper-half block with separate
	// foreground/background colors, so render two sampled image rows per cell row.
	target := stdimage.NewNRGBA(stdimage.Rect(0, 0, cols, rows*2))
	draw.CatmullRom.Scale(target, target.Bounds(), img, img.Bounds(), draw.Over, nil)

	var b strings.Builder
	b.Grow(rows * (cols*41 + 5))
	for y := 0; y < rows; y++ {
		for x := 0; x < cols; x++ {
			top := compositeNRGBA(target.NRGBAAt(x, y*2), bg)
			bottom := compositeNRGBA(target.NRGBAAt(x, y*2+1), bg)
			fmt.Fprintf(&b, "\x1b[38;2;%d;%d;%dm\x1b[48;2;%d;%d;%dm▀", top.R, top.G, top.B, bottom.R, bottom.G, bottom.B)
		}
		b.WriteString("\x1b[0m")
		if y < rows-1 {
			b.WriteByte('\n')
		}
	}
	s := b.String()
	return Result{
		Protocol:    ProtocolANSI,
		Display:     s,
		Full:        s,
		WidthCells:  cols,
		HeightCells: rows,
		CacheKey:    cacheKey,
	}
}

func compositeNRGBA(src color.NRGBA, bg color.NRGBA) color.NRGBA {
	if src.A == 255 {
		return src
	}
	if src.A == 0 {
		return bg
	}
	alpha := float64(src.A) / 255.0
	return color.NRGBA{
		R: uint8(float64(src.R)*alpha + float64(bg.R)*(1-alpha) + 0.5),
		G: uint8(float64(src.G)*alpha + float64(bg.G)*(1-alpha) + 0.5),
		B: uint8(float64(src.B)*alpha + float64(bg.B)*(1-alpha) + 0.5),
		A: 255,
	}
}
