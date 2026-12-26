package termimage

import (
	"image"
	"image/color"
	"os"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestViewportANSIReservationAndReuse(t *testing.T) {
	path := writeTestPNG(t, image.Rect(0, 0, 400, 300), func(x, y int) color.Color {
		return color.NRGBA{R: byte(x), G: byte(y), B: 50, A: 128}
	})
	req := Request{Path: path, Mode: ModeViewport, Protocol: ProtocolANSI, CellWidthPx: 10, CellHeightPx: 20, MaxCols: 80, MaxRows: 10}
	eager, err := RenderWithEnvironment(req, Environment{})
	must.NoErr(t, err, "render eager preview")
	// A cached eager result must not bypass the reservation, or vice versa.
	req.DeferANSI = true
	for _, width := range []int{80, 79} {
		req.MaxCols = width
		layout, err := RenderWithEnvironment(req, Environment{})
		must.NoErr(t, err, "reserve preview")
		if layout.Display != "" || layout.Upload != "" || layout.WidthCells != eager.WidthCells || layout.HeightCells != eager.HeightCells {
			t.Fatalf("unexpected reservation: %dx%d, %d display bytes", layout.WidthCells, layout.HeightCells, len(layout.Display))
		}
		got, err := RenderViewportANSI(path, layout.WidthCells, layout.HeightCells, nil)
		must.NoErr(t, err, "render reserved preview")
		if got.Display == "" || got.Display != eager.Display {
			t.Fatal("reserved and eager output differ")
		}
		if _, ok := getCached(got.CacheKey); !ok {
			t.Fatal("missing cached preview")
		}
	}
	cols, rows := eager.WidthCells, eager.HeightCells
	prior, err := RenderViewportANSI(path, cols, rows, nil)
	must.NoErr(t, err, "read cached preview")
	lighter, err := RenderViewportANSI(path, cols, rows, color.White)
	must.NoErr(t, err, "change background")
	if lighter.Display == prior.Display {
		t.Fatal("reused stale background")
	}
	other, err := RenderViewportANSI(path, cols-1, rows, nil)
	must.NoErr(t, err, "change width")
	if other.WidthCells != cols-1 || other.HeightCells != rows {
		t.Fatal("refitted reserved cells")
	}
	later := time.Now().Add(time.Hour)
	must.NoErr(t, os.Chtimes(path, later, later), "change mtime")
	changed, err := RenderViewportANSI(path, cols, rows, nil)
	must.NoErr(t, err, "render updated image")
	if changed.CacheKey == prior.CacheKey {
		t.Fatal("reused stale source")
	}
}
