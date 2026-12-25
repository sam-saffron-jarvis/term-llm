package termimage

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func testAnimation() *gif.GIF {
	palette := color.Palette{color.Transparent, color.White, color.Black}
	frame := func(x int, index byte) *image.Paletted {
		img := image.NewPaletted(image.Rect(x, 0, x+1, 1), palette)
		img.Pix[0] = index
		return img
	}
	return &gif.GIF{
		Config: image.Config{Width: 2, Height: 1, ColorModel: palette},
		Image:  []*image.Paletted{frame(0, 1), frame(0, 2), frame(1, 1), frame(0, 2)},
		Delay:  []int{10, 20, 30, 40}, Disposal: []byte{gif.DisposalNone, gif.DisposalPrevious, gif.DisposalBackground, gif.DisposalNone},
	}
}

func TestITermGIFPreservesBytes(t *testing.T) {
	a := testAnimation()
	var data, out bytes.Buffer
	must.NoErr(t, gif.EncodeAll(&data, a))
	must.NoErr(t, WriteGIF(&out, ProtocolITerm, data.Bytes(), a))
	header, body, ok := strings.Cut(out.String(), ":")
	if !ok || !strings.HasPrefix(header, "\x1b]1337;File=") || !strings.Contains(header, "inline=1") || !strings.HasSuffix(body, "\a\r\n") {
		t.Fatalf("invalid inline image: %q", out.String())
	}
	got, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(body, "\a\r\n"))
	must.NoErr(t, err)
	if !bytes.Equal(got, data.Bytes()) {
		t.Fatal("original GIF was transcoded")
	}
}

func TestKittyGIFCompositesFramesAndPlaysAfterExit(t *testing.T) {
	var out bytes.Buffer
	req := normalizeRequest(Request{Mode: ModeViewport})
	must.NoErr(t, writeKittyGIF(&out, testAnimation(), req, 1, 1))
	s := out.String()
	for _, want := range []string{"r=1,z=100,", "z=200,", "z=300,", "z=400,", "a=p,U=1,", "s=3,v=1,", "\U0010eeee"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q", want)
		}
	}
	// Read the transmitted PNGs, not just the escape headers. Frame 2 is
	// temporary; frame 3 restores white at x=0, then clears x=1 on disposal.
	clear, white, black := color.RGBA{}, color.RGBA{255, 255, 255, 255}, color.RGBA{A: 255}
	want := [][2]color.RGBA{{white, clear}, {black, clear}, {white, white}, {black, clear}}
	n := 0
	for _, cmd := range strings.Split(s, "\x1b\\") {
		_, payload, ok := strings.Cut(cmd, ";")
		if !ok || !strings.HasPrefix(cmd, "\x1b_G") {
			continue
		}
		img, err := png.Decode(base64.NewDecoder(base64.StdEncoding, strings.NewReader(payload)))
		must.NoErr(t, err)
		for x := range 2 {
			got := color.RGBAModel.Convert(img.At(x, 0))
			if got != want[n][x] {
				t.Fatalf("frame %d pixel %d: %v, want %v", n, x, got, want[n][x])
			}
		}
		n++
	}
	if n != len(want) {
		t.Fatal(n)
	}
}

func TestKittyGIFContinuationAndLoopCount(t *testing.T) {
	var out bytes.Buffer
	writeKittyPNG(&out, "a=f,i=7,f=100,z=20,q=2,", "a=f,q=2,", strings.Repeat("A", 4100))
	if !strings.Contains(out.String(), "m=1;") || !strings.HasSuffix(out.String(), "\x1b_Ga=f,q=2,m=0;AAAA\x1b\\") {
		t.Fatal("invalid animation continuation")
	}
	for repeats, v := range map[int]int{-1: 2, 0: 1, 2: 4} {
		out.Reset()
		anim := testAnimation()
		anim.LoopCount = repeats
		must.NoErr(t, WriteGIF(&out, ProtocolKitty, nil, anim))
		if !strings.Contains(out.String(), fmt.Sprintf("s=3,v=%d,", v)) || !strings.HasSuffix(out.String(), "\r\n") {
			t.Errorf("wrong playback for loop count %d", repeats)
		}
	}
}
