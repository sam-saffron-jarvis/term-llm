package termimage

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"io"
	"strconv"

	"github.com/BourgeoisBear/rasterm"
)

// WriteGIF emits a validated animation for one-shot CLI display. The terminal
// owns playback after the command exits; no timer or redraw loop is needed.
func WriteGIF(w io.Writer, protocol Protocol, data []byte, anim *gif.GIF) error {
	// Match the CLI’s existing scrollback-stable Kitty placeholder placement.
	req := normalizeRequest(Request{Mode: ModeViewport})
	cw, ch := resolveCellSize(req)
	switch protocol {
	case ProtocolITerm:
		// Use the logical screen, not the (possibly partial) first frame.
		bounds := image.Rect(0, 0, anim.Config.Width, anim.Config.Height)
		cols, rows := fitBounds(bounds, req, cw, ch)
		opts := rasterm.ItermImgOpts{DisplayInline: true, Width: strconv.Itoa(cols), Height: strconv.Itoa(rows), Size: int64(len(data))}
		if err := rasterm.ItermCopyFileInlineWithOptions(w, bytes.NewReader(data), opts); err != nil {
			return err
		}
	case ProtocolKitty:
		if err := writeKittyGIF(w, anim, req, cw, ch); err != nil {
			return err
		}
	default:
		return fmt.Errorf("terminal protocol %s cannot play GIFs", protocol)
	}
	_, err := io.WriteString(w, "\r\n")
	return err
}

func writeKittyGIF(w io.Writer, anim *gif.GIF, req Request, cw, ch int) error {
	canvas := image.NewRGBA(image.Rect(0, 0, anim.Config.Width, anim.Config.Height))
	background := gifBackground(anim)
	draw.Draw(canvas, canvas.Bounds(), background, image.Point{}, draw.Src)
	var root Result
	var upload bytes.Buffer
	for i, frame := range anim.Image {
		// GIF frames can be transparent deltas. Compose at source resolution
		// before scaling; send independent PNGs so Kitty never needs GIF state.
		var previous []byte
		var disposal byte
		if len(anim.Disposal) > i {
			disposal = anim.Disposal[i]
		}
		if disposal == gif.DisposalPrevious {
			previous = bytes.Clone(canvas.Pix)
		}
		draw.Draw(canvas, frame.Bounds(), frame, frame.Bounds().Min, draw.Over)
		delay := max(10, anim.Delay[i]*10)
		if i == 0 {
			var err error
			root, err = renderKitty(canvas, req, cw, ch, "")
			if err != nil {
				return err
			}
			upload.WriteString(root.Upload)
			fmt.Fprintf(&upload, "\x1b_Ga=a,i=%d,r=1,z=%d,q=2\x1b\\", root.ImageID, delay)
		} else {
			png, err := encodePNGBase64(scaledForCells(canvas, root.WidthCells, root.HeightCells, cw, ch))
			if err != nil {
				return err
			}
			header := fmt.Sprintf("a=f,i=%d,f=100,z=%d,q=2,", root.ImageID, delay)
			writeKittyPNG(&upload, header, "a=f,q=2,", png)
		}
		if _, err := upload.WriteTo(w); err != nil {
			return err
		}
		switch disposal {
		case gif.DisposalPrevious:
			copy(canvas.Pix, previous)
		case gif.DisposalBackground:
			draw.Draw(canvas, frame.Bounds(), background, image.Point{}, draw.Src)
		}
	}
	// GIF counts repeats after the first play (-1 means once). Kitty v=1
	// loops forever and v=n plays n-1 times.
	loops := 1
	if anim.LoopCount != 0 {
		loops = max(2, anim.LoopCount+2)
	}
	_, err := fmt.Fprintf(w, "%s\x1b_Ga=a,i=%d,s=3,v=%d,q=2\x1b\\%s", root.Place, root.ImageID, loops, root.Display)
	return err
}

// Use a transparent canvas for transparent GIFs, otherwise the logical
// screen's background index in the global palette when one is present.
func gifBackground(anim *gif.GIF) *image.Uniform {
	palette, _ := anim.Config.ColorModel.(color.Palette)
	if int(anim.BackgroundIndex) < len(palette) {
		for _, c := range anim.Image[0].Palette {
			if _, _, _, a := c.RGBA(); a == 0 {
				return image.Transparent
			}
		}
		return image.NewUniform(palette[anim.BackgroundIndex])
	}
	return image.Transparent
}
