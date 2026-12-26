package termimage

import (
	"fmt"
	"image"
	"image/color"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestKittyDeleteImageSequenceDeduplicatesInLinearOrder(t *testing.T) {
	got := KittyDeleteImageSequence(7, 0, 42, 7)
	want := "\x1b_Ga=d,d=I,i=7,q=2\x1b\\\x1b_Ga=d,d=I,i=42,q=2\x1b\\"
	if got != want {
		t.Fatalf("delete sequence = %q, want %q", got, want)
	}
}

func TestKittyUploadsDeleteOnlyTheirOwnImage(t *testing.T) {
	path := writeTestPNG(t, image.Rect(0, 0, 20, 20), func(x, y int) color.Color { return color.White })
	for _, mode := range []Mode{ModeViewport, ModeOneShot} {
		res, err := RenderWithEnvironment(Request{Path: path, Mode: mode, Protocol: ProtocolKitty}, Environment{})
		must.NoErr(t, err, "render Kitty image")
		// Omitting d=I defaults to deleting all visible placements, even with i= set.
		want := fmt.Sprintf("\x1b_Ga=d,d=I,i=%d,q=2\x1b\\\x1b_Ga=t,", res.ImageID)
		if !strings.HasPrefix(res.Upload, want) || strings.Count(res.Upload, "\x1b_Ga=d,") != 1 {
			t.Fatalf("%s: expected one scoped delete before transmit, got %q", mode, res.Upload)
		}
	}
	if got := KittyDeletePlacementSequence(42, 7); got != "\x1b_Ga=d,d=i,i=42,p=7,q=2\x1b\\" {
		t.Fatalf("hiding a placement must preserve image data, got %q", got)
	}
}

func BenchmarkKittyDeleteImageSequence(b *testing.B) {
	ids := make([]uint32, 4096)
	for i := range ids {
		ids[i] = uint32(i + 1)
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(ids)))
	for b.Loop() {
		_ = KittyDeleteImageSequence(ids...)
	}
}

func TestCleanupSequenceKittyOnly(t *testing.T) {
	if got := CleanupSequence(Environment{ForcedProtocol: "kitty"}); !strings.Contains(got, "a=d,d=A") {
		t.Fatalf("forced kitty cleanup = %q, want delete visible placements", got)
	}
	if got := CleanupSequence(Environment{KittyWindowID: "1"}); !strings.Contains(got, "a=d,d=A") {
		t.Fatalf("detected kitty cleanup = %q, want delete visible placements", got)
	}
	if got := CleanupSequence(Environment{ForcedProtocol: "ansi", KittyWindowID: "1"}); got != "" {
		t.Fatalf("forced ansi cleanup = %q, want empty", got)
	}
	if got := CleanupSequence(Environment{Term: "xterm-256color"}); got != "" {
		t.Fatalf("non-kitty cleanup = %q, want empty", got)
	}
}
