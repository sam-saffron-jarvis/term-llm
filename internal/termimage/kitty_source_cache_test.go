package termimage

import (
	"image"
	"image/color"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestDirectKittySourceCache(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	p1 := writeTestPNG(t, image.Rect(0, 0, 400, 300), func(x, y int) color.Color { return color.RGBA{R: 200, A: 255} })
	p2 := writeTestPNG(t, image.Rect(0, 0, 400, 300), func(x, y int) color.Color { return color.RGBA{B: 200, A: 255} })
	var cache SourceCache
	(*SourceCache)(nil).Clear()
	req := func(path string, mode Mode, cols int) Request {
		return Request{Path: path, Mode: mode, Protocol: ProtocolKitty, DirectPlacement: true, CellWidthPx: 10, CellHeightPx: 20, MaxCols: cols, MaxRows: 20, SourceCache: &cache}
	}
	render := func(path string, mode Mode, cols int) {
		t.Helper()
		_, err := RenderWithEnvironment(req(path, mode, cols), Environment{})
		must.NoErr(t, err, "render")
	}

	if render(p1, ModeViewport, 40); cache.img != nil {
		t.Fatal("ModeViewport populated SourceCache")
	}
	render(p1, ModeOneShot, 40)
	cache.Clear()
	if render(p1, ModeOneShot, 40); cache.img != nil {
		t.Fatal("cached scaled PNG decoded into SourceCache")
	}
	render(p1, ModeOneShot, 30)
	first := cache.img
	if render(p1, ModeOneShot, 20); cache.img != first || first == nil {
		t.Fatal("did not reuse decoded source across fitted sizes")
	}
	if render(p2, ModeOneShot, 30); cache.img == first {
		t.Fatal("second source did not evict first")
	}
	render(p1, ModeOneShot, 18)
	prev := cache.img
	stamp := time.Unix(1700000000, 0)
	must.NoErr(t, os.Chtimes(p1, stamp, stamp), "chtimes")
	if render(p1, ModeOneShot, 16); cache.img == prev {
		t.Fatal("mtime change did not invalidate")
	}
	prev = cache.img
	repl := writeTestPNG(t, image.Rect(0, 0, 400, 300), func(x, y int) color.Color { return color.RGBA{B: 200, A: 255} })
	must.NoErr(t, os.Chtimes(repl, stamp, stamp), "match mtime")
	must.NoErr(t, os.Rename(repl, p1), "replace")
	if render(p1, ModeOneShot, 14); cache.img == prev || cache.img.At(0, 0) == prev.At(0, 0) {
		t.Fatal("source replacement did not invalidate")
	}
	must.NoErr(t, os.Truncate(p1, 33), "truncate")
	must.NoErr(t, os.Chtimes(p1, stamp, stamp), "keep mtime")
	if _, err := RenderWithEnvironment(req(p1, ModeOneShot, 12), Environment{}); err == nil {
		t.Fatal("size change reused stale cached image")
	}

	info, err := os.Stat(p2)
	must.NoErr(t, err, "stat")
	exact := image.NewRGBA(image.Rect(0, 0, 2048, 1024))
	ycbcr := image.NewYCbCr(image.Rect(0, 0, 64, 64), image.YCbCrSubsampleRatio420)
	_, gen := cache.get(p2, info)
	for _, tc := range []struct {
		img  image.Image
		want bool
	}{
		{exact, true}, {image.NewRGBA(image.Rect(0, 0, 2049, 1024)), false},
		{ycbcr, true}, {image.NewUniform(color.Black), false},
	} {
		cache.put(gen, p2, info, tc.img)
		if got, _ := cache.get(p2, info); (got == tc.img) != tc.want {
			t.Fatalf("retention mismatch for %T: got=%t want=%t", tc.img, got != nil, tc.want)
		}
	}
	cache.Clear()
	cache.put(gen, p2, info, ycbcr)
	if got, _ := cache.get(p2, info); got != nil {
		t.Fatal("stale generation repopulated after Clear")
	}
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := range 4 {
				if _, err := RenderWithEnvironment(req(p2, ModeOneShot, 12+i+j), Environment{}); err != nil {
					t.Errorf("concurrent render: %v", err)
				}
				cache.Clear()
			}
		}(i)
	}
	wg.Wait()
}
