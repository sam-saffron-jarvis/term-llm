package termimage

import (
	"encoding/base64"
	"image"
	"image/color"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestKittyViewportDefersPixelDecode(t *testing.T) {
	path := writeTestPNG(t, image.Rect(0, 0, 400, 300), func(x, y int) color.Color { return color.White })
	// Retain just the PNG signature and IHDR. Layout should work, painting should not.
	must.NoErr(t, os.Truncate(path, 33), "truncate after IHDR")
	req := Request{Path: path, Mode: ModeViewport, DirectPlacement: true, Protocol: ProtocolKitty, CellWidthPx: 10, CellHeightPx: 20, MaxCols: 20, MaxRows: 10}
	r, err := RenderWithEnvironment(req, Environment{})
	must.NoErr(t, err, "reserve rows")
	if r.WidthCells != 20 || r.HeightCells != 7 || r.ImageID != 0 || r.Upload != "" || r.Display != "" {
		t.Fatalf("unexpected layout: %+v", r)
	}
	req.Mode = ModeOneShot
	if _, err := RenderWithEnvironment(req, Environment{}); err == nil {
		t.Fatal("expected missing pixel data to fail when made visible")
	}
	req.Mode = ModeViewport
	req.Protocol = ProtocolANSI
	if _, err := RenderWithEnvironment(req, Environment{}); err == nil {
		t.Fatal("ANSI requires pixels")
	}
}

func TestDirectKittyReusesPixelsNotIDs(t *testing.T) {
	path := writeTestPNG(t, image.Rect(0, 0, 400, 300), func(x, y int) color.Color { return color.NRGBA{R: 170, A: 190} })
	render := func(width int) (string, uint32) {
		t.Helper()
		r, err := RenderWithEnvironment(Request{Path: path, Mode: ModeOneShot, Protocol: ProtocolKitty, DirectPlacement: true, CellWidthPx: 10, CellHeightPx: 20, MaxCols: width, MaxRows: 10}, Environment{})
		must.NoErr(t, err, "render")
		_, data, found := strings.Cut(r.Upload, ";")
		if !found || r.CellHeightPx != 20 || r.ImageID == 0 {
			t.Fatalf("bad Kitty upload: %+v", r)
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(data, "\x1b\\"))
		must.NoErr(t, err, "decode path")
		img, err := loadImage(string(raw))
		must.NoErr(t, err, "read scaled PNG")
		if img.Bounds() != image.Rect(0, 0, r.WidthCells*10, r.HeightCells*20) {
			t.Fatalf("incorrect dimensions: %v", img.Bounds())
		}
		return string(raw), r.ImageID
	}
	first, id := render(80)
	before, err := os.Stat(first)
	must.NoErr(t, err, "stat scaled image")
	second, id2 := render(79)
	after, err := os.Stat(second)
	must.NoErr(t, err, "stat reused image")
	if !os.SameFile(before, after) || id == id2 {
		t.Fatal("equivalent resize must reuse the file with a fresh terminal ID")
	}
	if smaller, _ := render(15); smaller == first {
		t.Fatal("different fitted dimensions reused the old image")
	}
	must.NoErr(t, os.Truncate(first, 35), "truncate cached PNG")
	render(80) // must recover and decode a complete PNG
	stamp := time.Unix(1700000000, 0)
	must.NoErr(t, os.Chtimes(path, stamp, stamp), "change source mtime")
	if changed, _ := render(80); changed == first {
		t.Fatal("source metadata change did not invalidate cached image")
	}
}
